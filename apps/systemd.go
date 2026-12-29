package apps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxUnits = 200
	// Enough to recognize a crash loop without flooding the reader.
	maxCrashesPerRead = 10
)

var (
	unitName = regexp.MustCompile(`^[A-Za-z0-9:_.\\@-]{1,255}\.service$`)
	// Servers that packages install outside /etc/systemd/system.
	wellKnown = []string{"nginx", "caddy", "apache2", "httpd", "postgresql", "mysql", "mysqld", "mariadb", "redis", "redis-server", "mongod", "php-fpm", "docker"}
	ownUnits  = []string{"vpsagent.service", "vpsagent-apps.service", "vpsagent-update.service", "vpsagent-recover.service", "vpsmon.service"}
)

const unitProperties = "Id,Type,LoadState,ActiveState,SubState,Result,NRestarts,ExecMainCode,ExecMainStatus,ActiveEnterTimestampMonotonic,ExecMainExitTimestampMonotonic,MemoryCurrent,MemoryMax,CPUUsageNSec,FragmentPath,InvocationID"

// Systemd reads services by comparing two readings, so it sees every failure that
// systemd counted, but gives several between readings one time. Create it with
// NewSystemd.
type Systemd struct {
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
	uptime   func() ([]byte, error)
	previous map[string]unit
	at       time.Time
}

func NewSystemd() *Systemd {
	return &Systemd{run: runCommand, uptime: func() ([]byte, error) { return os.ReadFile("/proc/uptime") }}
}

type unit struct {
	id, kind, load, active, sub, result, fragment, invocation string
	restarts, status                                          int
	entered, exited                                           time.Duration // Since boot.
	memory, memoryLimit, cpu                                  uint64
}

// Read returns the services worth showing and what happened to them since the last
// call. The first call has nothing to compare with and returns no events.
func (s *Systemd) Read(ctx context.Context) ([]App, []Event, error) {
	names, err := s.names(ctx)
	if err != nil {
		return nil, nil, err
	}
	units := map[string]unit{}
	if len(names) > 0 {
		out, err := s.run(ctx, "systemctl", append([]string{"show", "--no-pager", "-p", unitProperties, "--"}, names...)...)
		if err != nil {
			return nil, nil, err
		}
		units = parseUnits(string(out))
	}
	uptime, err := s.uptime()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	return s.compare(units, now, bootTime(string(uptime), now))
}

// names picks failed units, units from /etc/systemd/system and well-known servers.
// Units seen before stay in the list, because a stopped one leaves the others.
func (s *Systemd) names(ctx context.Context) ([]string, error) {
	out, err := s.run(ctx, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) >= 4 && fields[1] == "loaded" && unitName.MatchString(fields[0]) && !strings.HasPrefix(fields[0], "-") {
			names = append(names, fields[0])
		}
	}
	for name := range s.previous {
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (u unit) shown(known bool) bool {
	if u.load != "loaded" || slices.Contains(ownUnits, u.id) {
		return false
	}
	// A oneshot that ran once at boot is setup work, not an app. Report its failure.
	if u.active == "failed" || known {
		return true
	}
	if u.kind == "oneshot" {
		return false
	}
	base, _, _ := strings.Cut(strings.TrimSuffix(u.id, ".service"), "@")
	return strings.HasPrefix(u.fragment, "/etc/systemd/system/") && u.active != "inactive" ||
		u.active != "inactive" && (slices.Contains(wellKnown, base) || strings.HasPrefix(base, "php") && strings.HasSuffix(base, "-fpm"))
}

func parseUnits(output string) map[string]unit {
	units := map[string]unit{}
	for block := range strings.SplitSeq(output, "\n\n") {
		values := map[string]string{}
		for line := range strings.Lines(block) {
			if name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "="); ok {
				values[name] = value
			}
		}
		number := func(name string) uint64 { // "[not set]" and "infinity" become 0.
			n, _ := strconv.ParseUint(values[name], 10, 64)
			return n
		}
		if !unitName.MatchString(values["Id"]) {
			continue
		}
		status := int(number("ExecMainStatus"))
		if code := values["ExecMainCode"]; code == "2" || code == "3" {
			status += 128 // Ended by a signal. Use the number a shell and Docker show.
		}
		units[values["Id"]] = unit{
			id: values["Id"], kind: values["Type"], load: values["LoadState"], active: values["ActiveState"], sub: values["SubState"],
			result: values["Result"], fragment: values["FragmentPath"], invocation: values["InvocationID"],
			restarts: int(number("NRestarts")), status: status,
			entered: time.Duration(number("ActiveEnterTimestampMonotonic")) * time.Microsecond,
			exited:  time.Duration(number("ExecMainExitTimestampMonotonic")) * time.Microsecond,
			memory:  number("MemoryCurrent"), memoryLimit: number("MemoryMax"), cpu: number("CPUUsageNSec"),
		}
	}
	return units
}

func bootTime(uptime string, now time.Time) time.Time {
	first, _, _ := strings.Cut(strings.TrimSpace(uptime), " ")
	seconds, _ := strconv.ParseFloat(first, 64)
	return now.Add(-time.Duration(seconds * float64(time.Second)))
}

func (s *Systemd) compare(units map[string]unit, now, boot time.Time) ([]App, []Event, error) {
	first := s.previous == nil
	kept := map[string]unit{}
	var apps []App
	var events []Event
	for _, id := range sortedKeys(units) {
		u := units[id]
		before, known := s.previous[id]
		if !u.shown(known) {
			continue
		}
		if len(kept) == maxUnits {
			break
		}
		kept[id] = u
		app := u.app(boot)
		if elapsed := now.Sub(s.at); known && elapsed > 0 && u.invocation == before.invocation && u.cpu >= before.cpu {
			app.CPUPercent = min(100, 100*float64(u.cpu-before.cpu)/float64(elapsed.Nanoseconds())/float64(runtime.NumCPU()))
		}
		apps = append(apps, app)
		if !first {
			events = append(events, u.changes(before, known, now, boot)...)
		}
	}
	s.previous, s.at = kept, now
	return apps, events, nil
}

func (u unit) app(boot time.Time) App {
	app := App{
		Key: "systemd:" + u.id, Kind: KindService, Name: strings.TrimSuffix(u.id, ".service"), State: u.state(), Health: HealthNone,
		RestartCount: u.restarts, MemoryBytes: u.memory, MemoryLimitBytes: u.memoryLimit,
	}
	if app.State == StateRunning {
		app.Instances = 1
		if u.entered > 0 {
			app.StartedAt = boot.Add(u.entered).UTC().Truncate(time.Second)
		}
	}
	return app
}

func (u unit) state() string {
	switch {
	case u.active == "failed":
		return StateFailed
	case u.sub == "auto-restart" || u.sub == "auto-restart-queued":
		return StateRestarting
	case u.active == "active" && u.sub == "exited":
		return StateFinished
	case u.active == "active" || u.active == "reloading" || u.active == "refreshing":
		return StateRunning
	case u.active == "activating":
		return StateRestarting
	}
	return StateStopped
}

// changes explains the difference between two readings. systemd resets a unit's
// counters when somebody stops or starts it, so a lower count is not a crash.
func (u unit) changes(before unit, known bool, now, boot time.Time) []Event {
	event := func(kind string, at time.Time) Event {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%d/%d", u.id, kind, u.invocation, u.restarts, u.exited))
		return Event{ID: hex.EncodeToString(sum[:16]), Key: "systemd:" + u.id, Type: kind, At: at.UTC(), Unit: u.id}
	}
	// A service that is new since the last reading starts from zero restarts.
	crashes := min(max(0, u.restarts-before.restarts), maxCrashesPerRead)
	if u.active == "failed" && (!known || before.active != "failed" || u.exited != before.exited) {
		crashes = max(1, crashes)
	}
	if crashes > 0 {
		at := now
		if u.exited > 0 {
			at = boot.Add(u.exited)
		}
		crash := event(EventCrashed, at)
		// While it runs again, systemd still reports the previous exit only until
		// the new process starts. Leave the code out when it is no longer there.
		if u.exited > 0 && u.result != "success" {
			status := u.status
			crash.ExitCode, crash.OOM = &status, u.result == "oom-kill"
		}
		events := []Event{crash}
		for n := 1; n < crashes; n++ {
			extra := crash
			extra.ExitCode = nil
			sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d", crash.ID, n))
			extra.ID = hex.EncodeToString(sum[:16])
			events = append(events, extra)
		}
		return events
	}
	was, is := before.state(), u.state()
	switch {
	case !known && is == StateRunning, known && is == StateRunning && (was != StateRunning && was != StateRestarting || u.invocation != before.invocation && u.restarts <= before.restarts):
		return []Event{event(EventStarted, boot.Add(u.entered))}
	case known && is == StateStopped && was != StateStopped && was != StateFailed:
		return []Event{event(EventStopped, now)}
	}
	return nil
}

// Logs returns the redacted end of a service's journal.
func (s *Systemd) Logs(ctx context.Context, name string) (string, error) {
	if !unitName.MatchString(name) || strings.HasPrefix(name, "-") {
		return "", errors.New("invalid service name")
	}
	out, err := s.run(ctx, "journalctl", "--no-pager", "--quiet", "-o", "cat", "-n", strconv.Itoa(logLines), "-u", name)
	if err != nil {
		return "", err
	}
	return cleanLog(string(out)), nil
}

func sortedKeys(units map[string]unit) []string {
	keys := make([]string, 0, len(units))
	for key := range units {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxResponseBytes {
		return 0, errors.New("command output exceeds limit")
	}
	return b.Buffer.Write(p)
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var out cappedBuffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "SYSTEMD_COLORS=0"}
	cmd.Stdout, cmd.WaitDelay = &out, 200*time.Millisecond
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out.Bytes(), nil
}
