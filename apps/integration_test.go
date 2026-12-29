package apps

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests start real containers and services. Run them as root on a throwaway
// Linux machine with Docker and systemd:
//
//	VPSMONLIB_INTEGRATION=1 go test ./apps -run Integration
func integration(t *testing.T) {
	t.Helper()
	if os.Getenv("VPSMONLIB_INTEGRATION") != "1" {
		t.Skip("set VPSMONLIB_INTEGRATION=1 to use Docker and systemd")
	}
}

func command(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func TestIntegrationDocker(t *testing.T) {
	integration(t)
	command(t, "docker", "pull", "-q", "alpine:3.20")
	command(t, "docker", "pull", "-q", "alpine:3.21")
	docker := NewDocker(DefaultDockerSocket)
	if _, err := docker.Apps(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	var events []Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		docker.Watch(ctx, time.Now(), func(e Event) { mu.Lock(); events = append(events, e); mu.Unlock() })
	}()
	time.Sleep(500 * time.Millisecond)

	start := func(name string, args ...string) {
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", "vpsmonlib-"+name).Run() })
		command(t, "docker", append([]string{"run", "-d", "--name", "vpsmonlib-" + name, "-e", "ENV_SECRET=topsecret", "-l", "label.secret=topsecret"}, args...)...)
	}
	start("crash", "alpine:3.20", "sh", "-c", "echo out; sleep 0.2; echo 'boom password=topsecret' >&2; exit 3")
	start("busy", "-m", "64m", "-p", "127.0.0.1:18999:80", "alpine:3.20", "sh", "-c", "while :; do :; done")
	start("oom", "-m", "24m", "--memory-swap", "24m", "alpine:3.20", "sh", "-c", "sleep 0.5; tail /dev/zero")
	command(t, "docker", "stop", "-t", "1", "vpsmonlib-busy")
	command(t, "docker", "rm", "-f", "vpsmonlib-busy")
	start("busy", "-m", "64m", "-p", "127.0.0.1:18999:80", "alpine:3.21", "sh", "-c", "while :; do :; done")
	time.Sleep(time.Second)
	if _, err := docker.Apps(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	apps, err := docker.Apps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done

	short := map[string][]string{}
	for _, e := range events {
		text := e.Type
		if e.OOM {
			text += " oom"
		}
		short[strings.TrimPrefix(e.Key, "container:vpsmonlib-")] = append(short[strings.TrimPrefix(e.Key, "container:vpsmonlib-")], text)
	}
	for name, want := range map[string][]string{"crash": {"started", "crashed"}, "oom": {"started", "crashed oom"}, "busy": {"started", "stopped", "deployed"}} {
		if !slices.Equal(short[name], want) {
			t.Errorf("%s: %v, want %v", name, short[name], want)
		}
	}
	byName := map[string]App{}
	for _, app := range apps {
		byName[strings.TrimPrefix(app.Name, "vpsmonlib-")] = app
	}
	busy := byName["busy"]
	if busy.State != StateRunning || busy.CPUPercent < 5 || busy.CPUPercent > 100 || busy.MemoryBytes == 0 || busy.MemoryLimitBytes != 64<<20 || busy.StartedAt.IsZero() || len(busy.Ports) != 1 || busy.Ports[0] != (Port{"127.0.0.1", 18999, "tcp"}) {
		t.Errorf("running container: %+v", busy)
	}
	if byName["crash"].State != StateFailed {
		t.Errorf("crashed container: %+v", byName["crash"])
	}
	crash := events[slices.IndexFunc(events, func(e Event) bool { return e.Type == EventCrashed && e.Key == "container:vpsmonlib-crash" })]
	log, err := docker.Logs(t.Context(), crash.ContainerID)
	if err != nil || log != "out\nboom password=[redacted]" && log != "boom password=[redacted]\nout" {
		t.Errorf("log %q %v", log, err)
	}
	if everything, _ := json.Marshal([]any{apps, events, log}); strings.Contains(string(everything), "topsecret") {
		t.Error("a secret from the container's configuration was returned")
	}
	if _, err := NewDocker("/nonexistent.sock").Apps(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("without Docker: %v", err)
	}
}

func TestIntegrationSystemd(t *testing.T) {
	integration(t)
	unit := func(name, body string) {
		path := "/etc/systemd/system/vpsmonlib-" + name + ".service"
		t.Cleanup(func() {
			exec.Command("systemctl", "stop", "vpsmonlib-"+name).Run()
			os.Remove(path)
			exec.Command("systemctl", "daemon-reload").Run()
			exec.Command("systemctl", "reset-failed").Run()
		})
		if err := os.WriteFile(path, []byte("[Service]\n"+body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	unit("ok", "ExecStart=/bin/sleep 600\n")
	unit("loop", "ExecStart=/bin/sh -c 'echo boom token=topsecret; exit 4'\nRestart=always\nRestartSec=300ms\nStartLimitIntervalSec=0\n")
	unit("oom", "ExecStart=/usr/bin/tail /dev/zero\nMemoryMax=20M\nMemorySwapMax=0\n")
	command(t, "systemctl", "daemon-reload")
	systemd := NewSystemd()
	if _, events, err := systemd.Read(t.Context()); err != nil || len(events) != 0 {
		t.Fatal(events, err)
	}
	command(t, "systemctl", "start", "vpsmonlib-ok", "vpsmonlib-loop", "vpsmonlib-oom")
	kinds := map[string]map[string]int{}
	collect := func() map[string]App {
		apps, events, err := systemd.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			name := strings.TrimSuffix(strings.TrimPrefix(e.Key, "systemd:vpsmonlib-"), ".service")
			text := e.Type
			if e.OOM {
				text += " oom"
			}
			if kinds[name] == nil {
				kinds[name] = map[string]int{}
			}
			kinds[name][text]++
			if age := time.Since(e.At); strings.HasPrefix(e.Key, "systemd:vpsmonlib-") && (age < -time.Second || age > 10*time.Second) {
				t.Errorf("%s happened %s ago", name, age)
			}
		}
		byName := map[string]App{}
		for _, app := range apps {
			byName[strings.TrimPrefix(app.Name, "vpsmonlib-")] = app
		}
		return byName
	}
	time.Sleep(1500 * time.Millisecond)
	apps := collect()
	time.Sleep(1500 * time.Millisecond)
	collect()
	command(t, "systemctl", "stop", "vpsmonlib-ok")
	collect()
	if apps["ok"].State != StateRunning || apps["ok"].MemoryBytes == 0 || apps["oom"].State != StateFailed {
		t.Errorf("%+v", apps)
	}
	if k := kinds["ok"]; k["started"] != 1 || k["stopped"] != 1 || len(k) != 2 {
		t.Errorf("ok: %v", k)
	}
	if k := kinds["loop"]; k["crashed"] < 3 || k["crashed oom"] != 0 {
		t.Errorf("loop: %v", k)
	}
	if k := kinds["oom"]; k["crashed oom"] != 1 || len(k) != 1 {
		t.Errorf("oom: %v", k)
	}
	if log, err := systemd.Logs(t.Context(), "vpsmonlib-loop.service"); err != nil || !strings.Contains(log, "boom token=[redacted]") || strings.Contains(log, "topsecret") {
		t.Errorf("log %q %v", log, err)
	}
}
