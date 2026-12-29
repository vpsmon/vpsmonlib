package apps

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type dockerEvent struct {
	Action string `json:"Action"`
	Actor  struct {
		ID         string `json:"ID"`
		Attributes struct {
			labels
			Name     string `json:"name"`
			ExitCode string `json:"exitCode"`
			Signal   string `json:"signal"`
		} `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

var eventFields = fields{
	"Action": nil, "timeNano": nil,
	"Actor": {"ID": nil, "Attributes": withLabels(fields{"name": nil, "exitCode": nil, "signal": nil})},
}

const (
	// survivedOOM is how long to wait for a container to exit after an out-of-memory
	// event before concluding that only a process inside it was killed. In recordings
	// the exit follows within 50 ms.
	survivedOOM = 5 * time.Second
	// lateOOM is how long to wait for the reason when a container was killed and
	// nobody asked for it. Docker can report the exit first.
	lateOOM = 2 * time.Second
	// A pool of workers can lose one every second. Say so once in a while.
	repeatOOM = time.Minute
	// stopWindow is how long a stop signal can explain an exit. A process can ignore
	// the signal and crash much later. Docker's default grace period is ten seconds.
	stopWindow = 10 * time.Minute
	// maxImages bounds what is remembered about apps that no longer exist.
	maxImages = 1000
)

// facts supplies what an event does not say.
type facts interface {
	// imageID returns a container's image, or "".
	imageID(containerID string) string
	// oomKilled reports Docker's out-of-memory flag. It is reset when the container
	// starts again, so it can confirm a kill but not rule one out.
	oomKilled(containerID string) bool
	// stopSignal returns the signal that "docker stop" sends, or "" for SIGTERM.
	stopSignal(containerID string) string
}

type run struct {
	key         string
	stopAt      time.Time // A stop signal was last sent through Docker.
	crashed     bool      // It ended in a crash and has not started since.
	outcome     string    // How it last ended, as an event type.
	oomAt       time.Time // The first out-of-memory kill not yet reported.
	oomSource   dockerEvent
	oomReported time.Time
	unexplained *Event // A kill whose reason may still arrive.
}

type knownImage struct {
	id        string
	container string
	gone      bool // Its container was removed.
}

// classifier turns Docker's low-level events into what happened to an app. The
// rules follow recordings of Docker 29 in testdata:
//
//   - Every requested stop, restart, kill, removal and deploy of a running container
//     sends a "kill" event before "die". A crash has none.
//   - "stop" can come before "die". Stopping a container that waits to be restarted
//     sends only "stop".
//   - A graceful stop ends with 143, or 137 after a timeout. Those are not crashes.
//   - An out-of-memory kill usually sends "oom" before "die", but it can come later
//     or not at all.
type classifier struct {
	facts  facts
	runs   map[string]*run       // By container.
	images map[string]knownImage // Last image that each app started from, by key.

	// Reading resumes at the time of the last event, which Docker then repeats.
	// Events can arrive slightly out of order, so time alone cannot tell them apart.
	recent [64]string
	next   int
}

func newClassifier(facts facts) *classifier {
	return &classifier{facts: facts, runs: map[string]*run{}, images: map[string]knownImage{}}
}

// feed takes one Docker event. Call settle about every second as well.
func (c *classifier) feed(e dockerEvent) []Event {
	var held []Event
	if current := c.runs[e.Actor.ID]; current != nil && current.unexplained != nil {
		// Nothing about this container may be reported before its last exit.
		current.unexplained.OOM = e.Action == "oom"
		held, current.unexplained = []Event{*current.unexplained}, nil
	}
	return append(held, c.classify(e)...)
}

func (c *classifier) classify(e dockerEvent) []Event {
	id := e.Actor.ID
	if id == "" || e.Actor.Attributes.oneOff() {
		return nil
	}
	identity := fmt.Sprintf("%s/%s/%d", id, e.Action, e.TimeNano)
	if slices.Contains(c.recent[:], identity) {
		return nil
	}
	c.recent[c.next] = identity
	c.next = (c.next + 1) % len(c.recent)
	at := time.Unix(0, e.TimeNano)
	// Health results are appended to the action: "health_status: unhealthy".
	action, detail, _ := strings.Cut(e.Action, ": ")
	current := c.runs[id]
	if current == nil {
		current = &run{}
		c.runs[id] = current
	}
	// Compose renames a new container after creating it, so names can change.
	current.key, _, _ = e.Actor.Attributes.identity(e.Actor.Attributes.Name)
	switch action {
	case "kill":
		if c.stops(id, e.Actor.Attributes.Signal) {
			current.stopAt = at
		}
	case "stop":
		if current.crashed {
			current.crashed, current.outcome = false, EventStopped
			return []Event{newEvent(e, current.key, EventStopped, c.images[current.key].id)}
		}
	case "oom":
		// Keep the first one: a later kill must not postpone the report. After a crash
		// it can only be a late explanation.
		if current.oomAt.IsZero() && !current.crashed {
			current.oomAt, current.oomSource = at, e
		}
	case "start":
		restarted := current.crashed
		*current = run{key: current.key, oomReported: current.oomReported}
		image := c.facts.imageID(id)
		previous := c.images[current.key].id
		if image != "" {
			c.images[current.key] = knownImage{id: image, container: id}
		}
		if image != "" && previous != "" && image != previous {
			return []Event{newEvent(e, current.key, EventDeployed, image)}
		}
		if !restarted { // Docker restarting a crashed container adds nothing new.
			return []Event{newEvent(e, current.key, EventStarted, image)}
		}
	case "die":
		stopping := !current.stopAt.IsZero() && at.Sub(current.stopAt) < stopWindow
		oom := !current.oomAt.IsZero()
		code, err := strconv.Atoi(e.Actor.Attributes.ExitCode)
		kind := EventCrashed
		if stopping {
			kind = EventStopped
		} else if err == nil && code == 0 {
			kind = EventFinished
		}
		*current = run{key: current.key, outcome: kind, crashed: kind == EventCrashed, oomReported: current.oomReported}
		event := newEvent(e, current.key, kind, c.images[current.key].id)
		if err == nil {
			event.ExitCode = &code
		}
		event.OOM = kind == EventCrashed && (oom || c.facts.oomKilled(id))
		if kind == EventCrashed && !event.OOM && code == 137 {
			current.unexplained = &event
			return nil
		}
		return []Event{event}
	case "health_status":
		if detail == HealthHealthy || detail == HealthUnhealthy {
			return []Event{newEvent(e, current.key, detail, c.images[current.key].id)}
		}
	case "destroy":
		if image := c.images[current.key]; image.container == id {
			// A deploy can remove the old container before starting the new one, so
			// the image is still needed.
			image.gone = true
			c.images[current.key] = image
		}
		delete(c.runs, id)
		if len(c.images) > maxImages {
			for key, image := range c.images {
				if image.gone {
					delete(c.images, key)
				}
			}
		}
	}
	return nil
}

// stops reports whether a signal asks a container to end. Others, such as a HUP to
// reload configuration, do not, unless the image chose one as its stop signal.
func (c *classifier) stops(id, sent string) bool {
	number, _ := strconv.Atoi(sent)
	switch number {
	case 2, 3, 9, 15:
		return true
	}
	return number != 0 && number == signalNumber(c.facts.stopSignal(id))
}

var signalNumbers = map[string]int{
	"HUP": 1, "INT": 2, "QUIT": 3, "ILL": 4, "TRAP": 5, "ABRT": 6, "BUS": 7, "FPE": 8, "KILL": 9, "USR1": 10, "SEGV": 11, "USR2": 12,
	"PIPE": 13, "ALRM": 14, "TERM": 15, "CHLD": 17, "CONT": 18, "STOP": 19, "TSTP": 20, "WINCH": 28, "IO": 29, "PWR": 30, "SYS": 31,
	"RTMIN": 34, "RTMAX": 64,
}

// signalNumber reads what an image can hold in STOPSIGNAL, such as "SIGUSR1",
// "USR1", "10" or "SIGRTMIN+3".
func signalNumber(name string) int {
	if number, err := strconv.Atoi(name); err == nil {
		return number
	}
	name = strings.TrimPrefix(strings.ToUpper(name), "SIG")
	if i := strings.IndexAny(name, "+-"); i > 0 {
		offset, err := strconv.Atoi(name[i:])
		if base := signalNumbers[name[:i]]; err == nil && base != 0 {
			return base + offset
		}
		return 0
	}
	return signalNumbers[name]
}

// settle reports what has waited long enough: kills without a known reason, and
// out-of-memory kills that the container survived.
func (c *classifier) settle(now time.Time) []Event {
	var events []Event
	for id, current := range c.runs {
		if held := current.unexplained; held != nil && now.Sub(held.At) >= lateOOM {
			held.OOM = c.facts.oomKilled(id)
			events, current.unexplained = append(events, *held), nil
		}
		if current.oomAt.IsZero() || now.Sub(current.oomAt) < survivedOOM {
			continue
		}
		if now.Sub(current.oomReported) >= repeatOOM {
			event := newEvent(current.oomSource, current.key, EventOOM, c.images[current.key].id)
			event.OOM = true
			events = append(events, event)
			current.oomReported = now
		}
		current.oomAt = time.Time{}
	}
	return events
}

func newEvent(e dockerEvent, key, kind, image string) Event {
	return Event{
		ID: eventID(e.Actor.ID, strconv.FormatInt(e.TimeNano, 10), kind), Key: key, Type: kind, At: time.Unix(0, e.TimeNano).UTC(),
		ImageID: image, ContainerID: e.Actor.ID,
	}
}

func eventID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "/")))
	return hex.EncodeToString(sum[:16])
}
