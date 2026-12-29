package apps

import (
	"context"
	"encoding/json"
	"errors"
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
	f.run = func(_ context.Context, _ int, name string, args ...string) ([]byte, error) {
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
	if !slices.Contains(f.command, "--cursor=start") || !slices.Contains(f.command, "_PID=1") {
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
	if id == messageStarted {
		entry["MESSAGE"] = "Started " + unit + ".service."
	}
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

// Before systemd 254, --after-cursor lost an entry in some cases. The last entry is
// therefore requested again and left out here.
func TestTheJournalIsReadWithoutGaps(t *testing.T) {
	now := time.Now()
	line := func(cursor, id string, extra ...string) string { return journalLine(now, cursor, "web", id, extra...) }
	crash := func(cursor string) string { return line(cursor, messageFailed) }

	f := newFakeSystemd(t)
	f.services(service("web", nil))
	f.events(crash("a"))
	if got := f.events(crash("a") + crash("b")); fmt.Sprint(got["web"]) != "[crashed]" {
		t.Errorf("the last entry counts twice or the next one is lost: %v", got)
	}
	// The last entry was deleted, so the journal answers with what follows it.
	if got := f.events(crash("d")); fmt.Sprint(got["web"]) != "[crashed]" {
		t.Errorf("after the journal was cleaned up: %v", got)
	}

	f = newFakeSystemd(t)
	f.services(service("web", nil))
	f.events("") // systemd has not written anything that matters yet.
	before := journalLine(now.Add(-time.Hour), "old", "web", messageFailed)
	after := journalLine(time.Now(), "new", "web", messageFailed)
	if got := f.events(before + after); fmt.Sprint(got["web"]) != "[crashed]" || !slices.ContainsFunc(f.command, func(a string) bool { return strings.HasPrefix(a, "--since=@") }) {
		t.Errorf("starting with an empty journal: %v %v", got, f.command)
	}

	f = newFakeSystemd(t)
	f.run = func(context.Context, int, string, ...string) ([]byte, error) { return nil, errors.New("no permission") }
	for range 2 {
		if _, err := f.Events(t.Context()); err == nil {
			t.Fatal("an unreadable journal must be reported")
		}
	}
	if !f.since.IsZero() {
		t.Error("the first successful call must still find the starting point")
	}
}

func TestJournalSpecialCases(t *testing.T) {
	now := time.Now()
	n := 0
	line := func(id string, extra ...string) string {
		n++
		return journalLine(now, fmt.Sprint(n), "web", id, extra...)
	}
	exit := func(message, code string) string {
		return line(messageExited, "MESSAGE", message+" process exited", "EXIT_CODE", "exited", "EXIT_STATUS", code)
	}
	repeat := func(times int, make func() string) (out string) {
		for range times {
			out += make()
		}
		return out
	}
	for name, test := range map[string]struct {
		journal string
		want    string
		kind    string
	}{
		"start limit": {repeat(2, func() string {
			return exit("Main", "1") + line(messageFailed, "UNIT_RESULT", "exit-code") + line(messageRestart)
		}) + line(messageFailed, "UNIT_RESULT", "start-limit-hit"), "[crashed 1 crashed 1]", "simple"},
		"old systemd":            {line("", "MESSAGE", "web.service: Main process exited, code=killed, status=9/KILL", "EXIT_CODE", "killed", "EXIT_STATUS", "9") + line(messageFailed, "UNIT_RESULT", "signal"), "[crashed 137]", "simple"},
		"oneshot":                {line(messageSucceeded) + line(messageStarted), "[finished 0]", "oneshot"},
		"finished message":       {line(messageSucceeded) + line(messageStarted, "MESSAGE", "Finished web.service."), "[finished 0]", "simple"},
		"skipped by a condition": {line(messageStarted, "MESSAGE", "web.service was skipped because of an unmet condition check.") + line(messageStarted, "MESSAGE", "Condition check resulted in Started things being skipped."), "[]", "simple"},
		"started":                {line(messageStarted), "[started]", "simple"},
		"failed reload":          {exit("Control", "1") + line(messageStopping) + line(messageSucceeded), "[stopped]", "simple"},
		"failed preparation":     {exit("Control", "7") + line(messageFailed), "[crashed 7]", "simple"},
		"hidden stop message":    {exit("Main", "143") + line(messageFailed, "UNIT_RESULT", "exit-code"), "[stopped 143]", "simple"},
		"ended by a memory kill": {exit("Main", "143") + line(messageFailed, "UNIT_RESULT", "oom-kill"), "[crashed 143 oom]", "simple"},
		"ended by a time limit":  {exit("Main", "143") + line(messageFailed, "UNIT_RESULT", "timeout"), "[crashed 143]", "simple"},
		"crash after many exits": {repeat(30, func() string { return line(messageSucceeded) }) + exit("Main", "9") + line(messageFailed), "last crashed 9", "simple"},
		"many exits after crash": {exit("Main", "9") + line(messageFailed) + repeat(30, func() string { return line(messageSucceeded) }), "first crashed 9", "simple"},
		"stop after many":        {repeat(30, func() string { return exit("Main", "9") + line(messageFailed) + line(messageRestart) }) + line(messageStarted) + line(messageStopping) + line(messageSucceeded), "last stopped", "simple"},
	} {
		f := newFakeSystemd(t)
		f.events(`{"__CURSOR":"start"}`)
		f.services(service("web", map[string]string{"Type": test.kind}))
		if test.kind == "oneshot" { // Shown only once it has failed.
			f.services(service("web", map[string]string{"Type": test.kind, "ActiveState": "failed"}))
		}
		got := f.events(test.journal)["web"]
		if got == nil {
			got = []string{}
		}
		text := fmt.Sprint(got)
		if place, _, ok := strings.Cut(test.want, " "); ok && place == "last" && len(got) == maxEventsPerUnit {
			text = "last " + got[len(got)-1]
		} else if ok && place == "first" && len(got) == maxEventsPerUnit {
			text = "first " + got[0]
		}
		if text != test.want {
			t.Errorf("%s: %s, want %s", name, text, test.want)
		}
	}
}

func TestOnlyARunningServiceSurvivedAMemoryKill(t *testing.T) {
	kill := journalLine(time.Now().Add(-time.Minute), "kill", "web", messageOOM)
	for state, want := range map[string]string{"active": "[oom oom]", "deactivating": "[]", "failed": "[]"} {
		f := newFakeSystemd(t)
		f.events(`{"__CURSOR":"start"}`)
		f.services(service("web", nil))
		f.units = []string{service("web", map[string]string{"ActiveState": state})}
		got := f.events(kill)["web"]
		if got == nil {
			got = []string{}
		}
		if fmt.Sprint(got) != want {
			t.Errorf("%s: %v, want %s", state, got, want)
		}
		if state != "deactivating" {
			continue
		}
		// It ends minutes later, because of that kill.
		if got := f.events(journalLine(time.Now(), "end", "web", messageFailed)); fmt.Sprint(got["web"]) != "[crashed oom]" {
			t.Errorf("slow end: %v", got)
		}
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

// A caller that was restarted reads what it missed.
func TestStartAtReportsWhatWasMissed(t *testing.T) {
	now := time.Now()
	line := func(ago time.Duration, unit, cursor, id string, extra ...string) string {
		return journalLine(now.Add(-ago), cursor, unit, id, extra...)
	}
	f := newFakeSystemd(t)
	f.StartAt(now.Add(-15 * time.Second))
	f.services(service("web", nil), service("java", nil))
	got := f.events(line(time.Minute, "web", "old", messageFailed) +
		line(20*time.Second, "java", "stopping", messageStopping) +
		line(5*time.Second, "java", "end", messageFailed) +
		line(4*time.Second, "web", "crash", messageFailed) +
		line(3*time.Second, "unknown", "crash2", messageFailed))
	expectEvents(t, got, map[string][]string{"java": {"stopped"}, "web": {"crashed"}, "unknown": {"crashed"}})
	if since := fmt.Sprintf("--since=@%d", now.Add(-15*time.Second-stopWindow).Unix()); !slices.Contains(f.command, since) {
		t.Errorf("%v", f.command)
	}
	if got := f.events(line(3*time.Second, "unknown", "crash2", messageFailed) + line(0, "web", "next", messageFailed)); fmt.Sprint(got) != "map[web:[crashed]]" {
		t.Errorf("after that: %v", got)
	}
}

// Up to systemd 252, a full answer holds the oldest entries, so it can take several
// calls to get past what happened before.
func TestStartAtSkipsAllThatIsOlder(t *testing.T) {
	now := time.Now()
	f := newFakeSystemd(t)
	f.StartAt(now.Add(-15 * time.Second))
	f.services(service("web", nil), service("pool", nil))
	old := journalLine(now.Add(-time.Minute), "a", "web", messageFailed) + journalLine(now.Add(-time.Minute), "kill", "pool", messageOOM)
	for _, cursor := range []string{"b", "c"} {
		if got := f.events(old); len(got) != 0 {
			t.Fatalf("reported the past: %v", got)
		}
		old = journalLine(now.Add(-time.Minute), cursor, "web", messageFailed)
	}
	if got := f.events(journalLine(now, "new", "web", messageFailed)); fmt.Sprint(got["web"]) != "[crashed]" {
		t.Fatal(got)
	}
	// The clock is set back later on.
	if got := f.events(journalLine(now.Add(-time.Hour), "back", "web", messageFailed)); fmt.Sprint(got["web"]) != "[crashed]" {
		t.Fatal(got)
	}
	// The service survived the old kill. A later one is news, and a crash long after both
	// has another reason.
	if got := f.events(journalLine(now.Add(-time.Second*10), "kill2", "pool", messageOOM)); fmt.Sprint(got["pool"]) != "[oom oom]" {
		t.Fatal(got)
	}
	if got := f.events(journalLine(now, "end", "pool", messageFailed)); fmt.Sprint(got["pool"]) != "[crashed]" {
		t.Fatal(got)
	}

	// Both in the first answer.
	f = newFakeSystemd(t)
	f.StartAt(now.Add(-15 * time.Second))
	f.services(service("pool", nil))
	if got := f.events(journalLine(now.Add(-5*time.Minute), "old", "pool", messageOOM) + journalLine(now.Add(-10*time.Second), "new", "pool", messageOOM)); fmt.Sprint(got["pool"]) != "[oom oom]" {
		t.Fatal(got)
	}

	// One that is still ending because of the old kill crashed for that reason.
	f = newFakeSystemd(t)
	f.StartAt(now.Add(-15 * time.Second))
	f.services(service("pool", nil))
	f.units = []string{service("pool", map[string]string{"ActiveState": "deactivating"})}
	if got := f.events(journalLine(now.Add(-time.Minute), "kill", "pool", messageOOM)); len(got) != 0 {
		t.Fatal(got)
	}
	if got := f.events(journalLine(now, "end", "pool", messageFailed)); fmt.Sprint(got["pool"]) != "[crashed oom]" {
		t.Fatal(got)
	}
}

func TestCommandOutputIsLimited(t *testing.T) {
	out, err := runCommand(t.Context(), maxCommandBytes, "sh", "-c", "echo first; head -c 30000000 /dev/zero | tr '\\0' x")
	if !errors.Is(err, errOutputLimit) || len(out) > maxCommandBytes || !strings.HasPrefix(string(out), "first\n") {
		t.Fatal(len(out), err)
	}
	// A log keeps the newest lines, which come first. Nothing else accepts half an answer.
	f := newFakeSystemd(t)
	f.run = func(context.Context, int, string, ...string) ([]byte, error) {
		return []byte(`{"MESSAGE":"the reason"}` + "\n" + `{"MESSAGE":"cut o`), fmt.Errorf("journalctl: %w", errOutputLimit)
	}
	if log, err := f.Logs(t.Context(), "web.service", time.Time{}); err != nil || strings.TrimSpace(log) != "the reason" {
		t.Fatalf("%q %v", log, err)
	}
	if _, err := f.Services(t.Context()); err == nil {
		t.Fatal("half a list is not a list")
	}
}

func TestAServiceStoppedLongAgoDidNotFail(t *testing.T) {
	failed := func(result, code string) string {
		return service("web", map[string]string{"ActiveState": "failed", "SubState": "failed", "Result": result, "ExecMainCode": "1", "ExecMainStatus": code})
	}
	for _, test := range [][3]string{{"exit-code", "143", StateStopped}, {"exit-code", "1", StateFailed}, {"oom-kill", "143", StateFailed}} {
		if app := newFakeSystemd(t).services(failed(test[0], test[1]))["web"]; app.State != test[2] {
			t.Errorf("%v: %s", test, app.State)
		}
	}
}

func TestLogsEndAtAMoment(t *testing.T) {
	f := newFakeSystemd(t)
	f.journal = `{"MESSAGE":"boom\n  at main"}` + "\n" + `{"MESSAGE":[27,91,51,49,109,114,101,100]}` + "\n" + `{"MESSAGE":null}` + "\nnot json\n" + `{"MESSAGE":"first"}` + "\n"
	log, err := f.Logs(t.Context(), "web.service", time.Unix(1700000000, 42000))
	if err != nil || !slices.Contains(f.command, "--until=@1700000000.100042") || !slices.Contains(f.command, "--reverse") {
		t.Fatal(err, f.command)
	}
	if first, red, boom := strings.Index(log, "first"), strings.Index(log, "red"), strings.Index(log, "boom\n  at main"); first < 0 || red < first || boom < red {
		t.Fatalf("%q", log)
	}
}

func TestLogNamesCannotBecomeOptions(t *testing.T) {
	s := &Systemd{run: func(context.Context, int, string, ...string) ([]byte, error) {
		t.Error("command ran")
		return nil, nil
	}}
	for _, name := range []string{"--file=/etc/shadow", "-x.service", "a b.service", "../x.service", "web", "web.service\n", ""} {
		if _, err := s.Logs(t.Context(), name, time.Time{}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, id := range []string{"", "web", "../../images/json", "abcdef012345/../x", "ABCDEF012345"} {
		if _, err := NewDocker("/nonexistent").Logs(t.Context(), id); err == nil || strings.Contains(err.Error(), "unavailable") {
			t.Errorf("accepted container %q: %v", id, err)
		}
	}
}
