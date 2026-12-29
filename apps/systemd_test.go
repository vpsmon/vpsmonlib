package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// service renders systemctl show output as recorded from systemd 255.
func service(name string, values map[string]string) string {
	all := map[string]string{
		"Type": "simple", "Result": "success", "NRestarts": "0", "ExecMainExitTimestampMonotonic": "0", "ExecMainCode": "0", "ExecMainStatus": "0",
		"MemoryCurrent": "159744", "CPUUsageNSec": "0", "MemoryMax": "infinity", "LoadState": "loaded", "ActiveState": "active", "SubState": "running",
		"FragmentPath": "/etc/systemd/system/" + name + ".service", "ActiveEnterTimestampMonotonic": "100000000", "InvocationID": "one",
	}
	for key, value := range values {
		all[key] = value
	}
	out := "Id=" + name + ".service\n"
	for key, value := range all {
		out += key + "=" + value + "\n"
	}
	return out
}

func stopped(name string) string {
	return service(name, map[string]string{"ActiveState": "inactive", "SubState": "dead", "MemoryCurrent": "[not set]", "CPUUsageNSec": "[not set]", "ActiveEnterTimestampMonotonic": "0", "InvocationID": ""})
}

type fakeSystemd struct {
	*Systemd
	t       *testing.T
	units   []string
	journal string
	asked   []string
	command []string // The last journalctl command.
}

func newFakeSystemd(t *testing.T) *fakeSystemd {
	f := &fakeSystemd{t: t, Systemd: NewSystemd()}
	f.uptime = func() ([]byte, error) { return []byte("300.00 500.00\n"), nil }
	f.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "journalctl" {
			f.command = args
			return []byte(f.journal), nil
		}
		if args[0] == "show" {
			f.asked = args
			return []byte(strings.Join(f.units, "\n")), nil
		}
		var list string
		for _, unit := range f.units {
			id := strings.TrimPrefix(strings.SplitN(unit, "\n", 2)[0], "Id=")
			if !strings.Contains(unit, "ActiveState=inactive") { // Stopped units drop out of the list.
				list += id + " loaded active running Description\n"
			}
		}
		return []byte(list + "missing.service not-found inactive dead missing.service\n"), nil
	}
	return f
}

func (f *fakeSystemd) services(units ...string) map[string]App {
	f.t.Helper()
	f.units = units
	apps, err := f.Services(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	byName := map[string]App{}
	for _, app := range apps {
		byName[app.Name] = app
	}
	return byName
}

func (f *fakeSystemd) events(journal string) map[string][]string {
	f.t.Helper()
	f.journal = journal
	events, err := f.Events(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	result := map[string][]string{}
	for _, e := range events {
		text := e.Type
		if e.ExitCode != nil {
			text += fmt.Sprintf(" %d", *e.ExitCode)
		}
		if e.OOM {
			text += " oom"
		}
		name := strings.TrimSuffix(strings.TrimPrefix(e.Key, "systemd:"), ".service")
		result[name] = append(result[name], text)
	}
	return result
}

func TestRecordedSystemdJournal(t *testing.T) {
	recording, err := os.ReadFile("testdata/systemd-journal.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeSystemd(t)
	if got := f.events(`{"__CURSOR":"start","MESSAGE_ID":"` + messageFailed + `","UNIT":"t-old.service"}`); len(got) != 0 {
		t.Fatalf("the first call reports the past: %v", got)
	}
	var units []string
	for _, name := range []string{"clean", "java", "stubborn", "loop", "wait", "oom", "child", "signal", "ok"} {
		units = append(units, service("t-"+name, nil))
	}
	f.services(units...)
	got := f.events(string(recording))
	if !slices.Contains(f.command, "--after-cursor=start") || !slices.Contains(f.command, "_PID=1") {
		t.Errorf("journalctl %v", f.command)
	}
	loop := got["t-loop"]
	if len(loop) < 4 || loop[0] != "started" || loop[len(loop)-1] != "stopped" && loop[len(loop)-1] != "crashed 4" || slices.Contains(loop[1:len(loop)-1], "started") {
		t.Errorf("crash loop: %q", loop)
	}
	delete(got, "t-loop")
	expectEvents(t, got, map[string][]string{
		// Exiting without an error is not a crash, however often systemd restarts it.
		"t-clean": {"started", "finished 0", "finished 0", "finished 0", "finished 0", "stopped"},
		// A requested stop is not a crash, whatever the service answers.
		"t-java":     {"started", "stopped 143"},
		"t-stubborn": {"started", "stopped 137"},
		"t-ok":       {"started", "stopped", "started", "finished 0"},
		"t-wait":     {"started", "crashed 5", "stopped"}, // Stopped while waiting to restart.
		"t-oom":      {"started", "crashed 137 oom"},
		"t-child":    {"started", "oom oom"},
		"t-signal":   {"started", "crashed 139"},
		"t-once":     {"crashed 1"}, // Not in the snapshot, but failures always count.
	})
	apps := f.services(service("t-java", map[string]string{"ActiveState": "failed", "SubState": "failed"}), service("t-signal", map[string]string{"ActiveState": "failed", "SubState": "failed"}))
	if apps["t-java"].State != StateStopped || apps["t-signal"].State != StateFailed {
		t.Errorf("states contradict the events: %+v", apps)
	}
	if again := f.events(""); len(again) != 0 {
		t.Errorf("events without news: %v", again)
	}
}

func journalLine(at time.Time, cursor, unit, id string, extra ...string) string {
	entry := map[string]any{"__CURSOR": cursor, "__REALTIME_TIMESTAMP": fmt.Sprint(at.UnixMicro()), "MESSAGE_ID": id, "UNIT": unit + ".service", "MESSAGE": "Main process exited"}
	for i := 0; i+1 < len(extra); i += 2 {
		entry[extra[i]] = extra[i+1]
	}
	raw, _ := json.Marshal(entry)
	return string(raw) + "\n"
}

func TestJournalEventsAreBoundedAndTolerant(t *testing.T) {
	f := newFakeSystemd(t)
	f.events(`{"__CURSOR":"start"}`)
	f.services(service("web", nil))
	var journal strings.Builder
	for i := range 500 {
		journal.WriteString(journalLine(time.Now(), fmt.Sprint(i), "web", messageFailed))
	}
	// Long or binary fields arrive as null or as a list of bytes.
	journal.WriteString(`{"__CURSOR":"a","MESSAGE_ID":"` + messageFailed + `","UNIT":[119,101,98]}` + "\nnot json\n" + `{"__CURSOR":"b","UNIT":null}` + "\n")
	journal.WriteString(journalLine(time.Now(), "last", "vpsagent", messageFailed))
	if got := f.events(journal.String()); len(got) != 1 || len(got["web"]) != maxEventsPerUnit {
		t.Fatalf("%d units, %d events for web", len(got), len(got["web"]))
	}
	if f.cursor != "last" {
		t.Fatalf("continues from %q", f.cursor)
	}
}

func TestRepeatedMemoryKillsInAServiceAreReported(t *testing.T) {
	f := newFakeSystemd(t)
	f.events(`{"__CURSOR":"start"}`)
	f.services(service("pool", nil))
	past := time.Now().Add(-time.Minute)
	journal := ""
	for i := range 20 {
		journal += journalLine(past.Add(time.Duration(i)*time.Second), fmt.Sprint(i), "pool", messageOOM)
	}
	if got := f.events(journal); fmt.Sprint(got["pool"]) != "[oom oom]" {
		t.Fatal(got)
	}
	if got := f.events(journalLine(past, "again", "pool", messageOOM)); len(got) != 0 {
		t.Fatalf("reported again at once: %v", got)
	}
}

func TestServiceSnapshot(t *testing.T) {
	f := newFakeSystemd(t)
	app := f.services(service("web", nil))["web"]
	if app.State != StateRunning || app.Instances != 1 || app.MemoryBytes != 159744 || app.MemoryLimitBytes != 0 || time.Since(app.StartedAt).Round(5*time.Second) != 200*time.Second {
		t.Fatalf("%+v", app)
	}
	// A stopped service leaves systemd's list but is still shown.
	if app := f.services(stopped("web"))["web"]; app.State != StateStopped || app.Instances != 0 {
		t.Fatalf("%+v", app)
	}
	if app := f.services(service("web", map[string]string{"ActiveState": "activating", "SubState": "auto-restart", "NRestarts": "3"}))["web"]; app.State != StateRestarting || app.RestartCount != 3 {
		t.Fatalf("%+v", app)
	}
}

func TestOnlyUsefulServicesAreShown(t *testing.T) {
	f := newFakeSystemd(t)
	packaged := func(name string, values map[string]string) string {
		values["FragmentPath"] = "/usr/lib/systemd/system/" + name + ".service"
		return service(name, values)
	}
	failed := map[string]string{"ActiveState": "failed", "SubState": "failed"}
	apps := f.services(service("mine", nil), service("vpsagent", nil), packaged("cron", map[string]string{}), packaged("nginx", map[string]string{}),
		packaged("postgresql@16-main", map[string]string{}), packaged("php8.3-fpm", map[string]string{}), packaged("apt-daily", failed),
		service("setup", map[string]string{"Type": "oneshot", "SubState": "exited"}))
	for name, want := range map[string]bool{"mine": true, "vpsagent": false, "cron": false, "nginx": true, "postgresql@16-main": true, "php8.3-fpm": true, "apt-daily": true, "setup": false} {
		if _, shown := apps[name]; shown != want {
			t.Errorf("%s shown = %t", name, shown)
		}
	}
	if slices.Contains(f.asked, "missing.service") {
		t.Error("asked about a unit that does not exist")
	}
}

func TestLogNamesCannotBecomeOptions(t *testing.T) {
	s := &Systemd{run: func(context.Context, string, ...string) ([]byte, error) {
		t.Error("command ran")
		return nil, nil
	}}
	for _, name := range []string{"--file=/etc/shadow", "-x.service", "a b.service", "../x.service", "web", "web.service\n", ""} {
		if _, err := s.Logs(t.Context(), name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, id := range []string{"", "web", "../../images/json", "abcdef012345/../x", "ABCDEF012345"} {
		if _, err := NewDocker("/nonexistent").Logs(t.Context(), id); err == nil || strings.Contains(err.Error(), "unavailable") {
			t.Errorf("accepted container %q: %v", id, err)
		}
	}
}
