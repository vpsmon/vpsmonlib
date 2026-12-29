package apps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	maxUnits   = 200
	maxJournal = 5000 // Entries in one read.
	// Enough to recognize a crash loop without flooding the reader.
	maxEventsPerUnit = 10
	maxCommandBytes  = 8 << 20
	maxLogOutput     = 1 << 20 // Many times what a log keeps. More would slow down small servers.
)

var (
	unitName = regexp.MustCompile(`^[A-Za-z0-9:_.\\@-]{1,255}\.service$`)
	// Servers that packages install outside /etc/systemd/system.
	wellKnown = []string{"nginx", "caddy", "apache2", "httpd", "postgresql", "mysql", "mysqld", "mariadb", "redis", "redis-server", "mongod", "php-fpm", "docker"}
	ownUnits  = []string{"vpsagent.service", "vpsagent-apps.service", "vpsagent-update.service", "vpsagent-recover.service", "vpsmon.service"}
)

const unitProperties = "Id,Type,LoadState,ActiveState,SubState,NRestarts,ActiveEnterTimestampMonotonic,MemoryCurrent,MemoryMax,CPUUsageNSec,FragmentPath,InvocationID,Result,ExecMainCode,ExecMainStatus"

// Systemd reads services and their history. Create it with NewSystemd. Its methods
// must not be called at the same time.
type Systemd struct {
	run    func(ctx context.Context, limit int, name string, args ...string) ([]byte, error)
	uptime func() ([]byte, error)

	previous map[string]unit // Services in the last snapshot.
	at       time.Time
	cursor   string    // The last journal entry read.
	since    time.Time // Where to start while there is none.
	history  map[string]*unitHistory
	from     time.Time // See StartAt.
	began    time.Time // The first call to Events.
	caughtUp bool      // Read past what happened before since.
}

func NewSystemd() *Systemd {
	return &Systemd{run: runCommand, uptime: func() ([]byte, error) { return os.ReadFile("/proc/uptime") }, history: map[string]*unitHistory{}}
}

// StartAt makes the first call to Events report what happened since a moment, such as
// a restart of the caller. Only crashes are reported from before the first snapshot.
// An event has the same ID as when it was read before.
func (s *Systemd) StartAt(from time.Time) { s.from = from }

type unit struct {
	id, kind, load, active, sub, fragment, invocation string
	restarts                                          int
	entered                                           time.Duration // Since boot.
	askedToEnd                                        bool          // Its last exit code was 143.
	memory, memoryLimit, cpu                          uint64
}

// Services returns the services worth showing. CPU usage is measured between two
// calls, so the first call reports none. Call Events first: what happened decides
// whether a service that ended counts as stopped or failed.
func (s *Systemd) Services(ctx context.Context) ([]App, error) {
	names, err := s.names(ctx)
	if err != nil {
		return nil, err
	}
	units := map[string]unit{}
	if len(names) > 0 {
		out, err := s.run(ctx, maxCommandBytes, "systemctl", append([]string{"show", "--no-pager", "-p", unitProperties, "--"}, names...)...)
		if err != nil {
			return nil, err
		}
		units = parseUnits(string(out))
	}
	uptime, err := s.uptime()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	boot := bootTime(string(uptime), now)
	kept := map[string]unit{}
	apps := []App{}
	for _, id := range slices.Sorted(maps.Keys(units)) {
		u := units[id]
		before, known := s.previous[id]
		if len(kept) == maxUnits || !u.shown(known) {
			continue
		}
		kept[id] = u
		app := u.app(boot)
		if elapsed := now.Sub(s.at); known && elapsed > 0 && u.invocation == before.invocation && u.cpu >= before.cpu {
			app.CPUPercent = min(100, 100*float64(u.cpu-before.cpu)/float64(elapsed.Nanoseconds())/float64(runtime.NumCPU()))
		}
		// systemd calls a service failed when it exits with an error after a requested
		// stop, as Java programs do.
		if past := s.history[id]; app.State == StateFailed && (past != nil && past.outcome == EventStopped || (past == nil || past.outcome == "") && u.askedToEnd) {
			app.State = StateStopped
		}
		apps = append(apps, app)
	}
	s.previous, s.at = kept, now
	return apps, nil
}

// names picks loaded units. Services seen before stay in the list, because a
// stopped one leaves systemd's own.
func (s *Systemd) names(ctx context.Context) ([]string, error) {
	out, err := s.run(ctx, maxCommandBytes, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) >= 4 && fields[1] == "loaded" && validUnit(fields[0]) {
			names = append(names, fields[0])
		}
	}
	for name := range s.previous {
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func validUnit(name string) bool { return unitName.MatchString(name) && !strings.HasPrefix(name, "-") }

func (u unit) shown(known bool) bool {
	if u.load != "loaded" || slices.Contains(ownUnits, u.id) {
		return false
	}
	if u.active == "failed" || known {
		return true
	}
	// A oneshot that ran once at boot is setup work, not an app.
	if u.kind == "oneshot" || u.active == "inactive" {
		return false
	}
	base, _, _ := strings.Cut(strings.TrimSuffix(u.id, ".service"), "@")
	return strings.HasPrefix(u.fragment, "/etc/systemd/system/") || slices.Contains(wellKnown, base) ||
		strings.HasPrefix(base, "php") && strings.HasSuffix(base, "-fpm")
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
		if !validUnit(values["Id"]) {
			continue
		}
		units[values["Id"]] = unit{
			id: values["Id"], kind: values["Type"], load: values["LoadState"], active: values["ActiveState"], sub: values["SubState"],
			fragment: values["FragmentPath"], invocation: values["InvocationID"],
			restarts: int(number("NRestarts")), entered: time.Duration(number("ActiveEnterTimestampMonotonic")) * time.Microsecond,
			memory: number("MemoryCurrent"), memoryLimit: number("MemoryMax"), cpu: number("CPUUsageNSec"),
			askedToEnd: values["Result"] == "exit-code" && values["ExecMainCode"] == "1" && values["ExecMainStatus"] == "143",
		}
	}
	return units
}

func bootTime(uptime string, now time.Time) time.Time {
	first, _, _ := strings.Cut(strings.TrimSpace(uptime), " ")
	seconds, _ := strconv.ParseFloat(first, 64)
	return now.Add(-time.Duration(seconds * float64(time.Second)))
}

func (u unit) app(boot time.Time) App {
	app := App{
		Key: "systemd:" + short(u.id), Kind: KindService, Name: short(strings.TrimSuffix(u.id, ".service")), State: u.state(), Health: HealthNone,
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

// Messages that systemd gives a fixed ID in every version and language. Failures
// are read from the journal because the current state of a unit cannot explain
// them: its counters are reset, and its last result is replaced when it restarts.
const (
	messageStarted   = "39f53479d3a045ac8e11786248231fbf"
	messageStopping  = "de5b426a63be47a7b6ac3eaac82e2f6f" // Only for a requested stop.
	messageStopped   = "9d1aaa27d60140bd96365438aad20286"
	messageExited    = "98e322203f7a4ed290d09fe03c09fe15"
	messageSucceeded = "7ad2d189f7e94e70a38c781354912448"
	messageFailed    = "d9b373ed55a64feb8242e02dbe79a49c"
	messageRestart   = "5eb03494b6584870a536b337290809b3"
	messageOOM       = "fe6faa94e7774663a0da52717891d8ef"
)

type unitHistory struct {
	stopping, restarting bool
	exitCode             *int   // Of the main process.
	helperCode           *int   // Of a command that runs before or after it.
	outcome              string // How it last ended, as an event type.
	oomAt                time.Time
	oomID                string
	oomReported          time.Time
}

// text reads a journal field, which is null or a list of bytes when it is too long
// or not text.
type text string

func (t *text) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		*t = text(value)
	}
	return nil
}

type journalEntry struct {
	Cursor     text `json:"__CURSOR"`
	Time       text `json:"__REALTIME_TIMESTAMP"`
	ID         text `json:"MESSAGE_ID"`
	Message    text `json:"MESSAGE"`
	Unit       text `json:"UNIT"`
	ExitCode   text `json:"EXIT_CODE"` // "exited", "killed" or "dumped".
	ExitStatus text `json:"EXIT_STATUS"`
	Result     text `json:"UNIT_RESULT"`
}

// Events returns what happened since the last call. The first call only finds the
// place to start from, unless StartAt named one. Crashes are reported for every service, other events for
// those in the last snapshot from Services. Out of reach are
// memory kills before systemd 240, which count as crashes; requested stops of a unit that hides systemd's own messages with
// LogLevelMax=; and whatever happened while nobody called Events.
func (s *Systemd) Events(ctx context.Context) ([]Event, error) {
	args := []string{"--quiet", "--no-pager", "-o", "json", "--output-fields=MESSAGE_ID,MESSAGE,UNIT,EXIT_CODE,EXIT_STATUS,UNIT_RESULT", "_PID=1"}
	for _, id := range []string{messageStarted, messageStopping, messageStopped, messageExited, messageSucceeded, messageFailed, messageRestart, messageOOM} {
		args = append(args, "MESSAGE_ID="+id)
	}
	// systemd 239 reports exits without an ID.
	args = append(args, "+", "_PID=1", "EXIT_CODE=exited", "EXIT_CODE=killed", "EXIT_CODE=dumped")
	now := time.Now()
	first := s.since.IsZero()
	if first {
		s.began = now
	}
	switch {
	case first && !s.from.IsZero():
		// Start earlier than that: a stop explains the exit that follows it.
		s.since = s.from
		args = append(args, fmt.Sprintf("--since=@%d", s.from.Add(-stopWindow).Unix()), "-n", strconv.Itoa(maxJournal))
	case first:
		s.since = now
		args = append(args, "-n", "1")
	case s.cursor == "":
		args = append(args, fmt.Sprintf("--since=@%d", s.since.Unix()))
	default:
		// Start at the last entry and leave it out here. Before systemd 254,
		// --after-cursor drops one entry too many when the last one is gone.
		args = append(args, "--cursor="+s.cursor)
	}
	if !first {
		args = append(args, "-n", strconv.Itoa(maxJournal))
	}
	out, err := s.run(ctx, maxCommandBytes, "journalctl", args...)
	if err != nil {
		if first {
			s.since = time.Time{}
		}
		return nil, err
	}
	perUnit := map[string][]Event{}
	last := s.cursor
	for line := range bytes.Lines(out) {
		var entry journalEntry
		if json.Unmarshal(line, &entry) != nil || entry.Cursor == "" || string(entry.Cursor) == last {
			continue
		}
		if entry.ID == "" && entry.ExitCode != "" {
			entry.ID = messageExited
		}
		micros, _ := strconv.ParseInt(string(entry.Time), 10, 64)
		at := time.UnixMicro(micros)
		s.cursor = string(entry.Cursor)
		id := string(entry.Unit)
		if first && s.from.IsZero() || !validUnit(id) || slices.Contains(ownUnits, id) {
			continue
		}
		event, ok := s.follow(id, entry, at)
		// Older entries only explain later ones. Do not wait for the starting point for
		// long: the clock can be set back.
		if at.Before(s.since) && (last == "" || !s.from.IsZero() && !s.caughtUp && time.Since(s.began) < time.Minute) {
			s.history[id].oomID = "" // Not to be reported any more.
			continue
		}
		s.caughtUp = true
		if _, known := s.previous[id]; ok && (known || event.Type == EventCrashed) {
			perUnit[id] = append(perUnit[id], event)
		}
	}
	events, err := s.survivors(ctx, now)
	for _, id := range slices.Sorted(maps.Keys(perUnit)) {
		events = append(events, latest(perUnit[id])...)
	}
	for id := range s.history {
		if _, known := s.previous[id]; !known && len(s.history) > maxUnits {
			delete(s.history, id)
		}
	}
	slices.SortStableFunc(events, func(a, b Event) int { return a.At.Compare(b.At) })
	return events, err
}

// latest bounds the events of one service. It drops the oldest, but a crash only
// after everything else.
func latest(events []Event) []Event {
	for len(events) > maxEventsPerUnit {
		oldest := max(0, slices.IndexFunc(events[:len(events)-1], func(e Event) bool { return e.Type != EventCrashed }))
		events = slices.Delete(events, oldest, oldest+1)
	}
	return events
}

// survivors reports out-of-memory kills in services that still run. A service can
// also take minutes to end after one, which is not surviving.
func (s *Systemd) survivors(ctx context.Context, now time.Time) ([]Event, error) {
	var waiting []string
	for id, past := range s.history {
		if !past.oomAt.IsZero() && now.Sub(past.oomAt) >= survivedOOM {
			waiting = append(waiting, id)
		}
	}
	if len(waiting) == 0 {
		return nil, nil
	}
	slices.Sort(waiting)
	out, err := s.run(ctx, maxCommandBytes, "systemctl", append([]string{"show", "--no-pager", "-p", unitProperties, "--"}, waiting...)...)
	if err != nil {
		return nil, err
	}
	units := parseUnits(string(out))
	var events []Event
	for _, id := range waiting {
		past := s.history[id]
		if u := units[id]; u.active == "deactivating" {
			continue
		} else if u.state() == StateRunning && past.oomID != "" && now.Sub(past.oomReported) >= repeatOOM {
			event := unitEvent(id, past.oomID, EventOOM, past.oomAt)
			event.OOM = true
			events = append(events, event)
			past.oomReported = now
		}
		past.oomAt = time.Time{}
	}
	return events, nil
}

// follow applies one journal entry. The order is the same in all recordings:
//
//	crash:          exited, failed, then restart and started if it restarts
//	clean exit:     succeeded, then restart and started if it restarts
//	requested stop: stopping, exited if with an error, failed or succeeded, stopped
func (s *Systemd) follow(id string, entry journalEntry, at time.Time) (Event, bool) {
	past := s.history[id]
	if past == nil {
		past = &unitHistory{}
		s.history[id] = past
	}
	end := func(kind string) (Event, bool) {
		event := unitEvent(id, string(entry.Cursor), kind, at)
		event.ExitCode = past.exitCode
		event.OOM = kind == EventCrashed && (entry.Result == "oom-kill" || !past.oomAt.IsZero())
		*past = unitHistory{outcome: kind, oomReported: past.oomReported}
		return event, true
	}
	switch entry.ID {
	case messageStarted:
		// The same ID says "Finished" when a oneshot has ended and "skipped" when a
		// condition kept a unit from running. Older versions say "Started" for both a
		// service and a finished oneshot.
		if !strings.HasPrefix(string(entry.Message), "Started ") || s.previous[id].kind == "oneshot" {
			return Event{}, false
		}
		restarted := past.restarting
		*past = unitHistory{oomReported: past.oomReported}
		return unitEvent(id, string(entry.Cursor), EventStarted, at), !restarted
	case messageStopping:
		past.stopping = true
	case messageExited:
		if code, err := strconv.Atoi(string(entry.ExitStatus)); err == nil {
			if entry.ExitCode != "exited" {
				code += 128 // Ended by a signal. Use the number a shell and Docker show.
			}
			if strings.Contains(string(entry.Message), "Main process") {
				past.exitCode = &code
			} else {
				past.helperCode = &code // Explains only a failure, not a later clean end.
			}
		}
	case messageOOM:
		if past.oomAt.IsZero() || past.oomID == "" { // None yet, or only one from long ago.
			past.oomAt, past.oomID = at, string(entry.Cursor)
		}
	case messageFailed:
		if entry.Result == "start-limit-hit" {
			// systemd gives up after the crashes that were already reported.
			*past = unitHistory{outcome: EventCrashed, oomReported: past.oomReported}
			return Event{}, false
		}
		if past.exitCode == nil {
			past.exitCode = past.helperCode
		}
		// 143 is how a program ends when it is told to, even if the message about
		// stopping was hidden. systemd also tells it to end after a memory kill or a time
		// limit, and then gives that as the result.
		if past.stopping || entry.Result == "exit-code" && past.exitCode != nil && *past.exitCode == 143 {
			return end(EventStopped)
		}
		return end(EventCrashed)
	case messageSucceeded:
		if past.stopping {
			return end(EventStopped)
		}
		if past.exitCode == nil {
			zero := 0
			past.exitCode = &zero
		}
		return end(EventFinished)
	case messageStopped:
		// Stopping a service that waits to be restarted has no other message.
		if past.outcome == EventCrashed && !past.restarting {
			past.exitCode = nil
			return end(EventStopped)
		}
	case messageRestart:
		past.restarting = true
	}
	return Event{}, false
}

func unitEvent(id, source, kind string, at time.Time) Event {
	return Event{ID: eventID(id, source, kind), Key: "systemd:" + short(id), Type: kind, At: at.UTC(), Unit: id}
}

// lastWords is how much later than the end of a program its last output can be stored.
const lastWords = 100 * time.Millisecond

// message is a journal message. It is a list of bytes when it is not plain text, such
// as with colors.
type message string

func (m *message) UnmarshalJSON(raw []byte) error {
	var value string
	var data []int
	if json.Unmarshal(raw, &value) != nil && json.Unmarshal(raw, &data) == nil {
		bytes := make([]byte, len(data))
		for i, b := range data {
			bytes[i] = byte(b)
		}
		value = string(bytes)
	}
	*m = message(value)
	return nil
}

// Logs returns the redacted end of a service's journal as it was at a moment, such
// as that of a crash. The zero time means now.
func (s *Systemd) Logs(ctx context.Context, name string, until time.Time) (string, error) {
	if !validUnit(name) {
		return "", errors.New("invalid service name")
	}
	// Newest first: otherwise -n counts from the end of the journal, not from until.
	args := []string{"--no-pager", "--quiet", "--all", "--reverse", "-o", "json", "--output-fields=MESSAGE", "-n", strconv.Itoa(logLines), "-u", name}
	if !until.IsZero() {
		until = until.Add(lastWords)
		args = append(args, fmt.Sprintf("--until=@%d.%06d", until.Unix(), until.Nanosecond()/1000))
	}
	out, err := s.run(ctx, maxLogOutput, "journalctl", args...)
	if err != nil && !errors.Is(err, errOutputLimit) { // The newest lines come first.
		return "", err
	}
	var messages []string
	for line := range bytes.Lines(out) {
		var entry struct {
			Message message `json:"MESSAGE"`
		}
		if json.Unmarshal(line, &entry) == nil {
			messages = append(messages, string(entry.Message))
		}
	}
	slices.Reverse(messages)
	return cleanLog(strings.Join(messages, "\n")), nil
}

var errOutputLimit = errors.New("command output exceeds limit")

// cappedBuffer does not embed the buffer: io.Copy would use its ReadFrom, which has no
// limit.
type cappedBuffer struct {
	data  bytes.Buffer
	limit int
	full  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.data.Len()+len(p) > b.limit {
		b.full = true
		return 0, errOutputLimit
	}
	return b.data.Write(p)
}

// runCommand returns what fits together with errOutputLimit.
func runCommand(ctx context.Context, limit int, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	out := cappedBuffer{limit: limit}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "SYSTEMD_COLORS=0"}
	cmd.Stdout, cmd.WaitDelay = &out, 200*time.Millisecond
	err := cmd.Run()
	if out.full { // The command itself fails with a broken pipe.
		err = errOutputLimit
	}
	if err != nil {
		return out.data.Bytes(), fmt.Errorf("%s: %w", name, err)
	}
	return out.data.Bytes(), nil
}
