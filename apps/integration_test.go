package apps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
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
	began := time.Now()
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
	start("usr1", "--stop-signal", "SIGUSR1", "alpine:3.20", "sh", "-c", "trap 'exit 9' USR1; while :; do sleep 0.1; done")
	start("backoff", "--restart", "always", "alpine:3.20", "sh", "-c", "exit 1")
	startWithHugeLabel(t)
	start("ports", "--expose", "20000-31000", "alpine:3.20", "sleep", "60")
	time.Sleep(4 * time.Second)
	command(t, "docker", "stop", "-t", "1", "vpsmonlib-usr1", "vpsmonlib-backoff")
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
	for name, want := range map[string][]string{"crash": {"started", "crashed"}, "oom": {"started", "crashed oom"}, "busy": {"started", "stopped", "deployed"}, "usr1": {"started", "stopped"}, "huge": {"started"}, "ports": {"started"}} {
		if !slices.Equal(short[name], want) {
			t.Errorf("%s: %v, want %v", name, short[name], want)
			raw, _ := exec.Command("docker", "events", "--since", fmt.Sprint(began.Unix()), "--until", fmt.Sprint(time.Now().Unix()), "--filter", "container=vpsmonlib-"+name,
				"--format", "{{.TimeNano}} {{.Action}} {{.Actor.Attributes.exitCode}} {{.Actor.Attributes.signal}}").CombinedOutput()
			state, _ := exec.Command("docker", "inspect", "-f", "{{json .State}}", "vpsmonlib-"+name).CombinedOutput()
			t.Logf("Docker says:\n%s%s", raw, state)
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
	if backoff := short["backoff"]; len(backoff) < 3 || backoff[len(backoff)-1] != "stopped" {
		t.Errorf("stopped while waiting to restart: %v", backoff)
	}
	for name, want := range map[string]string{"crash": StateFailed, "oom": StateFailed, "usr1": StateStopped, "backoff": StateStopped, "huge": StateRunning, "ports": StateRunning} {
		if byName[name].State != want {
			t.Errorf("%s: %+v, want %s", name, byName[name], want)
		}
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

// startWithHugeLabel uses the API, because the docker command refuses such a label.
func startWithHugeLabel(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "vpsmonlib-huge").Run() })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", DefaultDockerSocket)
	}}}
	body, _ := json.Marshal(map[string]any{"Image": "alpine:3.20", "Cmd": []string{"sleep", "60"}, "Labels": map[string]string{"huge": strings.Repeat("x", 20<<20)}})
	res, err := client.Post("http://docker/containers/create?name=vpsmonlib-huge", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create: HTTP %d", res.StatusCode)
	}
	command(t, "docker", "start", "vpsmonlib-huge")
}

func TestIntegrationSystemd(t *testing.T) {
	integration(t)
	install := func(name, body string) {
		path := "/etc/systemd/system/vpsmonlib-" + name + ".service"
		t.Cleanup(func() {
			exec.Command("systemctl", "stop", "vpsmonlib-"+name).Run()
			os.Remove(path)
			exec.Command("systemctl", "daemon-reload").Run()
			exec.Command("systemctl", "reset-failed").Run()
		})
		if err := os.WriteFile(path, []byte("[Unit]\nStartLimitIntervalSec=0\n[Service]\n"+body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	install("ok", "ExecStart=/bin/sleep 600\n")
	install("late", "ExecStart=/bin/bash -c 'trap \"exit 143\" TERM; while :; do sleep 0.1; done'\n")
	install("broken", "ExecStart=/bin/bash -c 'sleep 0.1; exit 6'\n")
	install("once", "Type=oneshot\nExecStart=/bin/true\n")
	install("skipped", "ExecStart=/bin/sleep 600\n\n[Unit]\nConditionPathExists=/nonexistent\n")
	install("clean", "ExecStart=/bin/sleep 0.2\nRestart=always\nRestartSec=200ms\n")
	install("java", "ExecStart=/bin/bash -c 'trap \"exit 143\" TERM; while :; do sleep 0.1; done'\n")
	install("loop", "ExecStart=/bin/sh -c 'echo boom token=topsecret; exit 4'\nRestart=always\nRestartSec=300ms\n")
	install("oom", "ExecStart=/bin/bash -c 'x=a; while :; do x=$$x$$x; done'\nMemoryMax=20M\nMemorySwapMax=0\n")
	command(t, "systemctl", "daemon-reload")
	began := time.Now()
	systemd := NewSystemd()
	if events, err := systemd.Events(t.Context()); err != nil || len(events) != 0 {
		t.Fatal(events, err)
	}
	command(t, "systemctl", "start", "vpsmonlib-ok", "vpsmonlib-loop", "vpsmonlib-oom", "vpsmonlib-clean", "vpsmonlib-java")
	if _, err := systemd.Services(t.Context()); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]map[string]int{}
	ids := map[string]bool{}
	collect := func() map[string]App {
		events, err := systemd.Events(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		apps, err := systemd.Services(t.Context())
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
			ids[e.ID] = true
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
	command(t, "systemctl", "stop", "vpsmonlib-ok", "vpsmonlib-java")
	time.Sleep(200 * time.Millisecond)
	after := collect()
	if after["java"].State != StateStopped {
		t.Errorf("java after a requested stop: %+v", after["java"])
	}
	// Another reader that starts now knows the same, with the same event IDs.
	restarted := NewSystemd()
	if again, err := restarted.Services(t.Context()); err != nil || !slices.ContainsFunc(again, func(a App) bool { return a.Name == "vpsmonlib-java" && a.State == StateStopped }) {
		t.Errorf("java for a new reader: %+v %v", again, err)
	}
	restarted.StartAt(began)
	missed, err := restarted.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"vpsmonlib-oom", "vpsmonlib-java"} {
		same := false
		for _, e := range missed {
			same = same || strings.Contains(e.Key, name) && ids[e.ID]
			if strings.Contains(e.Key, "java") && e.Type == EventCrashed {
				t.Errorf("a requested stop became a crash: %+v", e)
			}
		}
		if !same {
			t.Errorf("%s: a new reader does not report the same event: %+v", name, missed)
		}
	}
	// Whatever comes first after a start must not be lost or misread.
	for name, want := range map[string]string{"late": "[stopped]", "broken": "[started crashed]", "once": "[]", "skipped": "[]"} {
		if name == "late" {
			command(t, "systemctl", "start", "vpsmonlib-late")
			time.Sleep(200 * time.Millisecond)
		}
		fresh := NewSystemd()
		if _, err := fresh.Events(t.Context()); err != nil {
			t.Fatal(err)
		}
		if name == "late" {
			command(t, "systemctl", "stop", "vpsmonlib-late")
			fresh.previous = map[string]unit{"vpsmonlib-late.service": {}}
		} else {
			kind := map[string]string{"once": "oneshot"}[name]
			fresh.previous = map[string]unit{"vpsmonlib-" + name + ".service": {kind: kind}}
			command(t, "systemctl", "start", "vpsmonlib-"+name)
		}
		time.Sleep(500 * time.Millisecond)
		events, err := fresh.Events(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, e := range events {
			if strings.HasPrefix(e.Key, "systemd:vpsmonlib-"+name+".") {
				got = append(got, e.Type)
			}
		}
		if name == "once" { // Its end is reported, a start is not.
			got = slices.DeleteFunc(got, func(kind string) bool { return kind == EventFinished })
		}
		if fmt.Sprint(got) != want {
			t.Errorf("%s: %v, want %s", name, got, want)
		}
	}
	if apps["ok"].State != StateRunning || apps["ok"].MemoryBytes == 0 || apps["oom"].State != StateFailed {
		t.Errorf("%+v", apps)
	}
	if k := kinds["ok"]; k["started"] != 1 || k["stopped"] != 1 || len(k) != 2 {
		t.Errorf("ok: %v", k)
	}
	if k := kinds["java"]; k["stopped"] != 1 || k["crashed"] != 0 {
		t.Errorf("java: %v", k)
	}
	if k := kinds["clean"]; k["finished"] < 3 || k["crashed"] != 0 {
		t.Errorf("clean: %v", k)
	}
	if k := kinds["loop"]; k["crashed"] < 3 || k["crashed oom"] != 0 {
		t.Errorf("loop: %v", k)
	}
	version, _ := exec.Command("systemctl", "--version").Output()
	old := strings.HasPrefix(string(version), "systemd 239") // Does not mention memory kills.
	if k := kinds["oom"]; k["crashed oom"]+k["crashed"] != 1 || k["crashed"] == 1 && !old {
		t.Errorf("oom: %v", k)
	}
	// The log of a crash, not of what the service wrote after it was started again.
	install("chatty", "ExecStart=/bin/bash -c 'if [ -e /run/vpsmonlib-chatty ]; then for i in {1..300}; do echo later $$i; done; sleep 600; fi; touch /run/vpsmonlib-chatty; for i in {1..1000}; do echo trace $$i; done; echo the reason; exit 3'\nRestart=always\nRestartSec=300ms\n")
	defer os.Remove("/run/vpsmonlib-chatty")
	command(t, "systemctl", "daemon-reload")
	fresh := NewSystemd()
	fresh.StartAt(time.Now())
	command(t, "systemctl", "start", "vpsmonlib-chatty")
	time.Sleep(2 * time.Second)
	chatty, err := fresh.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	crash := slices.IndexFunc(chatty, func(e Event) bool { return e.Unit == "vpsmonlib-chatty.service" && e.Type == EventCrashed })
	if crash < 0 {
		t.Fatalf("%+v", chatty)
	}
	if log, err := fresh.Logs(t.Context(), chatty[crash].Unit, chatty[crash].At); err != nil || !strings.Contains(log, "the reason") || !strings.Contains(log, "trace 990") || strings.Contains(log, "later") {
		t.Errorf("%v %q", err, log)
	}
	if log, err := systemd.Logs(t.Context(), "vpsmonlib-loop.service", time.Now()); err != nil || !strings.Contains(log, "boom token=[redacted]") || strings.Contains(log, "topsecret") {
		t.Errorf("log %q %v", log, err)
	}
}
