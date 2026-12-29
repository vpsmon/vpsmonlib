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

// dockerEvent decodes the parts of a Docker event used here. Its attributes also
// carry every label of the container, which are left out.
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

// survivedOOM is how long to wait for a container to exit after an out-of-memory
// event before concluding that only a process inside it was killed. In recordings
// the exit follows within 50 ms.
const survivedOOM = 5 * time.Second

// stopWindow is how long a stop signal can explain an exit. A process can ignore
// the signal and crash much later. Docker's default grace period is ten seconds.
const stopWindow = 10 * time.Minute

// facts supplies what an event does not say.
type facts interface {
	// imageID returns a container's image, or "".
	imageID(containerID string) string
	// oomKilled reports Docker's out-of-memory flag. It is reset when the container
	// starts again, so it can confirm a kill but not rule one out.
	oomKilled(containerID string) bool
}

type run struct {
	key       string
	stopAt    time.Time // A stop signal was last sent through Docker.
	crashed   bool      // The last exit was a crash, so the next start is a restart.
	oomAt     time.Time
	oomSource dockerEvent
}

// classifier turns Docker's low-level events into what happened to an app. The
// rules follow recordings of Docker 29 in testdata:
//
//   - Every requested stop, restart, kill, removal and deploy sends a "kill" event
//     before "die". A crash has none. "stop" is not useful: it can come first.
//   - A graceful stop ends with 143, or 137 after a timeout. Those are not crashes.
//   - An out-of-memory kill usually sends "oom" before "die", but not always.
type classifier struct {
	facts  facts
	runs   map[string]*run
	images map[string]string // Last image that each app started from, by key.

	// Reading resumes at the time of the last event, which Docker then repeats.
	// Events can arrive slightly out of order, so time alone cannot tell them apart.
	recent [64]string
	next   int
}

func newClassifier(facts facts) *classifier {
	return &classifier{facts: facts, runs: map[string]*run{}, images: map[string]string{}}
}

func (c *classifier) feed(e dockerEvent) []Event {
	if e.Actor.ID == "" || e.Actor.Attributes.oneOff() {
		return nil
	}
	identity := fmt.Sprintf("%s/%s/%d", e.Actor.ID, e.Action, e.TimeNano)
	if slices.Contains(c.recent[:], identity) {
		return nil
	}
	c.recent[c.next] = identity
	c.next = (c.next + 1) % len(c.recent)
	at := time.Unix(0, e.TimeNano)
	// Health results are appended to the action: "health_status: unhealthy".
	action, detail, _ := strings.Cut(e.Action, ": ")
	current := c.runs[e.Actor.ID]
	if current == nil {
		current = &run{}
		c.runs[e.Actor.ID] = current
	}
	// Compose renames a new container after creating it, so names can change.
	current.key, _, _ = e.Actor.Attributes.identity(e.Actor.Attributes.Name)
	switch action {
	case "kill":
		// Other signals, such as a HUP to reload configuration, do not stop it.
		switch e.Actor.Attributes.Signal {
		case "2", "3", "9", "15":
			current.stopAt = at
		}
	case "oom":
		current.oomAt, current.oomSource = at, e
	case "start":
		restarted := current.crashed
		*current = run{key: current.key}
		image := c.facts.imageID(e.Actor.ID)
		previous := c.images[current.key]
		if image != "" {
			c.images[current.key] = image
		}
		if image != "" && previous != "" && image != previous {
			return []Event{newEvent(e, current.key, EventDeployed, image)}
		}
		if !restarted { // Docker restarting a crashed container adds nothing new.
			return []Event{newEvent(e, current.key, EventStarted, image)}
		}
	case "die":
		stopping, oom := !current.stopAt.IsZero() && at.Sub(current.stopAt) < stopWindow, !current.oomAt.IsZero()
		*current = run{key: current.key}
		code, err := strconv.Atoi(e.Actor.Attributes.ExitCode)
		kind := EventCrashed
		if stopping {
			kind = EventStopped
		} else if err == nil && code == 0 {
			kind = EventFinished
		}
		event := newEvent(e, current.key, kind, c.images[current.key])
		if err == nil {
			event.ExitCode = &code
		}
		if kind == EventCrashed {
			current.crashed = true
			event.OOM = oom || c.facts.oomKilled(e.Actor.ID)
		}
		return []Event{event}
	case "health_status":
		if detail == HealthHealthy || detail == HealthUnhealthy {
			return []Event{newEvent(e, current.key, detail, c.images[current.key])}
		}
	case "destroy":
		delete(c.runs, e.Actor.ID)
	}
	return nil
}

// settle reports out-of-memory kills that the container survived.
func (c *classifier) settle(now time.Time) []Event {
	var events []Event
	for _, current := range c.runs {
		if !current.oomAt.IsZero() && now.Sub(current.oomAt) >= survivedOOM {
			event := newEvent(current.oomSource, current.key, EventOOM, c.images[current.key])
			event.OOM = true
			events = append(events, event)
			current.oomAt = time.Time{}
		}
	}
	return events
}

func newEvent(e dockerEvent, key, kind, image string) Event {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", e.Actor.ID, e.TimeNano, kind)))
	return Event{
		ID: hex.EncodeToString(sum[:16]), Key: key, Type: kind, At: time.Unix(0, e.TimeNano).UTC(),
		ImageID: image, ContainerID: e.Actor.ID,
	}
}
