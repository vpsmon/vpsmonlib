package apps

import (
	"context"
	"fmt"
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
	t     *testing.T
	units []string
	asked []string
}

func newFakeSystemd(t *testing.T) *fakeSystemd {
	f := &fakeSystemd{t: t}
	f.Systemd = &Systemd{
		uptime: func() ([]byte, error) { return []byte("300.00 500.00\n"), nil },
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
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
		},
	}
	return f
}

func (f *fakeSystemd) read(units ...string) (map[string]App, []string) {
	f.t.Helper()
	f.units = units
	apps, events, err := f.Read(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	byName, short := map[string]App{}, []string{}
	for _, app := range apps {
		byName[app.Name] = app
	}
	for _, e := range events {
		text := strings.TrimPrefix(e.Key, "systemd:") + " " + e.Type
		if e.ExitCode != nil {
			text += fmt.Sprintf(" %d", *e.ExitCode)
		}
		if e.OOM {
			text += " oom"
		}
		short = append(short, text)
	}
	return byName, short
}

func (f *fakeSystemd) expect(want []string, units ...string) map[string]App {
	f.t.Helper()
	apps, got := f.read(units...)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		f.t.Fatalf("got %q, want %q", got, want)
	}
	return apps
}

func TestServiceFailuresAndRequestedStops(t *testing.T) {
	f := newFakeSystemd(t)
	crashed := map[string]string{"ActiveState": "activating", "SubState": "auto-restart", "Result": "exit-code", "NRestarts": "3", "ExecMainCode": "1", "ExecMainStatus": "4", "ExecMainExitTimestampMonotonic": "232358833", "MemoryCurrent": "[not set]"}
	first := f.expect([]string{}, service("web", nil), service("worker", nil), service("job", nil))
	if app := first["web"]; app.State != StateRunning || app.Instances != 1 || app.MemoryBytes != 159744 || app.MemoryLimitBytes != 0 || time.Since(app.StartedAt).Round(5*time.Second) != 200*time.Second {
		t.Fatalf("%+v", app)
	}
	// systemd restarted "web" three times between readings.
	apps := f.expect([]string{"web.service crashed 4", "web.service crashed", "web.service crashed", "worker.service stopped"},
		service("web", crashed), stopped("worker"), service("job", nil))
	if apps["web"].State != StateRestarting || apps["worker"].State != StateStopped {
		t.Fatalf("%+v", apps)
	}
	f.expect([]string{}, service("web", crashed), stopped("worker"), service("job", nil)) // Nothing new.
	// A service that began to crash between readings was not known before.
	fresh := newFakeSystemd(t)
	fresh.expect([]string{})
	fresh.expect([]string{"web.service crashed 4", "web.service crashed", "web.service crashed"}, service("web", crashed))
	crashed["NRestarts"] = "5000"
	if _, events := fresh.read(service("web", crashed)); len(events) != maxCrashesPerRead {
		t.Fatalf("%d events from one reading", len(events))
	}
	// Starting it by hand resets the counter, which is not a crash.
	f.expect([]string{"job.service crashed 137 oom", "web.service started", "worker.service started"},
		service("web", map[string]string{"InvocationID": "two"}), service("worker", map[string]string{"InvocationID": "two"}),
		service("job", map[string]string{"ActiveState": "failed", "SubState": "failed", "Result": "oom-kill", "ExecMainCode": "2", "ExecMainStatus": "9", "ExecMainExitTimestampMonotonic": "244972096"}))
	f.expect([]string{"web.service started"}, service("web", map[string]string{"InvocationID": "three"}), service("worker", map[string]string{"InvocationID": "two"}))
}

func TestOnlyUsefulServicesAreShown(t *testing.T) {
	f := newFakeSystemd(t)
	packaged := func(name string, values map[string]string) string {
		values["FragmentPath"] = "/usr/lib/systemd/system/" + name + ".service"
		return service(name, values)
	}
	failed := map[string]string{"ActiveState": "failed", "SubState": "failed", "Result": "exit-code"}
	apps, _ := f.read(service("mine", nil), service("vpsagent", nil), packaged("cron", map[string]string{}), packaged("nginx", map[string]string{}),
		packaged("postgresql@16-main", map[string]string{}), packaged("php8.3-fpm", map[string]string{}), packaged("apt-daily", failed),
		service("setup", map[string]string{"Type": "oneshot", "SubState": "exited"}))
	for name, want := range map[string]bool{"mine": true, "vpsagent": false, "cron": false, "nginx": true, "postgresql@16-main": true, "php8.3-fpm": true, "apt-daily": true, "setup": false} {
		if _, shown := apps[name]; shown != want {
			t.Errorf("%s shown = %t", name, shown)
		}
	}
	for _, name := range f.asked {
		if name == "missing.service" {
			t.Error("asked about a unit that does not exist")
		}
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
