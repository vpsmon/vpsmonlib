package apps

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeFacts struct {
	images map[string]string
	oom    map[string]bool
	signal string
}

func (f fakeFacts) imageID(id string) string { return f.images[id] }
func (f fakeFacts) oomKilled(id string) bool { return f.oom[id] }
func (f fakeFacts) stopSignal(string) string { return f.signal }

func recorded(t *testing.T, name string) []dockerEvent {
	t.Helper()
	file, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var events []dockerEvent
	for scanner := bufio.NewScanner(file); scanner.Scan(); {
		var e dockerEvent
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	return events
}

// replay returns each app's events in short form, giving every container that has
// not been listed in images the image "old".
func replay(events []dockerEvent, images map[string]string, oom map[string]bool) map[string][]string {
	all := map[string]string{}
	for _, e := range events {
		all[e.Actor.ID] = "old"
		for prefix, image := range images {
			if strings.HasPrefix(e.Actor.ID, prefix) {
				all[e.Actor.ID] = image
			}
		}
	}
	c := newClassifier(fakeFacts{images: all, oom: oom})
	result := map[string][]string{}
	add := func(events []Event) {
		for _, e := range events {
			text := e.Type
			if e.ExitCode != nil {
				text += fmt.Sprintf(" %d", *e.ExitCode)
			}
			if e.OOM {
				text += " oom"
			}
			result[e.Key] = append(result[e.Key], text)
		}
	}
	for _, e := range events {
		add(c.settle(time.Unix(0, e.TimeNano)))
		add(c.feed(e))
	}
	add(c.settle(time.Unix(0, events[len(events)-1].TimeNano).Add(time.Minute)))
	return result
}

func expectEvents(t *testing.T, got map[string][]string, want map[string][]string) {
	t.Helper()
	for key, events := range want {
		if !slices.Equal(got[key], events) {
			t.Errorf("%s\n got %q\nwant %q", key, got[key], events)
		}
		delete(got, key)
	}
	if len(got) != 0 {
		t.Errorf("unexpected apps: %v", got)
	}
}

func TestRecordedDockerEvents(t *testing.T) {
	events := recorded(t, "docker-events.jsonl")
	expectEvents(t, replay(events, map[string]string{"8314": "new"}, nil), map[string][]string{
		"container:crash":   {"started", "crashed 3"},
		"container:oneshot": {"started", "finished 0"},
		// Stop, start, restart, kill, start, forced removal: all requested.
		"container:graceful": {"started", "stopped 0", "started", "stopped 0", "started", "stopped 137", "started", "stopped 137"},
		"container:stubborn": {"started", "stopped 137"},
		"container:term143":  {"started", "stopped 143"},
		"container:loop":     {"started", "crashed 1", "crashed 1", "crashed 1", "crashed 1", "crashed 1", "crashed 1", "stopped"},
		"container:oom":      {"started", "crashed 137 oom"},
		// Docker sent no out-of-memory event for the first kill of this loop.
		"container:oomloop":  {"started", "crashed 137", "crashed 137 oom", "crashed 137 oom"},
		"container:oomchild": {"started", "oom oom"},
		"container:sick":     {"started", "unhealthy", "healthy"},
		"compose:shop/api":   {"started", "stopped 143", "deployed", "stopped 143", "started", "stopped 143"},
	})
}

func TestDockerFlagConfirmsAnOOMWithoutItsEvent(t *testing.T) {
	events := recorded(t, "docker-events.jsonl")
	flagged := map[string]bool{}
	for _, e := range events {
		if e.Actor.Attributes.Name == "oomloop" {
			flagged[e.Actor.ID] = true
		}
	}
	if got := replay(events, nil, flagged)["container:oomloop"]; got[1] != "crashed 137 oom" {
		t.Fatal(got)
	}
}

func TestRecordedSwarmEvents(t *testing.T) {
	// Swarm replaces a failed container instead of restarting it.
	got := replay(recorded(t, "swarm-events.jsonl"), map[string]string{"d0ca": "new", "27ae": "new"}, nil)
	expectEvents(t, got, map[string][]string{
		"swarm:shop-web": {"started", "started", "stopped 0", "deployed", "stopped 0", "started", "stopped 0", "stopped 0"},
		"swarm:shop-bad": {"started", "crashed 7", "started", "crashed 7", "started", "crashed 7"},
	})
}

func testEvent(at int64, action string, attributes map[string]string) dockerEvent {
	raw, _ := json.Marshal(map[string]any{"Action": action, "timeNano": at, "Actor": map[string]any{"ID": "aaaaaaaaaaaa", "Attributes": attributes}})
	var e dockerEvent
	json.Unmarshal(raw, &e)
	return e
}

func TestRepeatedEventsAfterAReconnectChangeNothing(t *testing.T) {
	c := newClassifier(fakeFacts{})
	name := map[string]string{"name": "web", "signal": "15", "exitCode": "143"}
	kill, die := testEvent(1, "kill", name), testEvent(2, "die", name)
	c.feed(kill)
	first := c.feed(die)
	if len(first) != 1 || first[0].Type != EventStopped {
		t.Fatal(first)
	}
	// Docker includes the last event again; without its "kill" it looks like a crash.
	if again := append(c.feed(kill), c.feed(die)...); len(again) != 0 {
		t.Fatal(again)
	}
}

func TestOnlyARecentStopSignalExplainsAnExit(t *testing.T) {
	for name, test := range map[string]struct {
		signal string
		after  time.Duration
		want   string
	}{
		"stopped":                 {"15", 30 * time.Second, EventStopped},
		"ignored, crashed later":  {"15", time.Hour, EventCrashed},
		"reloaded, crashed later": {"1", time.Second, EventCrashed},
	} {
		c := newClassifier(fakeFacts{})
		c.feed(testEvent(1, "kill", map[string]string{"name": "web", "signal": test.signal}))
		got := c.feed(testEvent(1+int64(test.after), "die", map[string]string{"name": "web", "exitCode": "1"}))
		if len(got) != 1 || got[0].Type != test.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestComposeRunIsNotItsService(t *testing.T) {
	c := newClassifier(fakeFacts{})
	labels := map[string]string{"name": "shop-api-run-1", "com.docker.compose.project": "shop", "com.docker.compose.service": "api", "com.docker.compose.oneoff": "True", "exitCode": "1"}
	if got := c.feed(testEvent(1, "die", labels)); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestMergeReplicasAndLeftovers(t *testing.T) {
	running := func(created int64, health string) container {
		return container{created: created, app: App{Key: "swarm:web", State: StateRunning, Health: health, CPUPercent: 10, MemoryBytes: 5, RestartCount: 1, Ports: []Port{{"0.0.0.0", 80, "tcp"}}}}
	}
	failed := container{created: 9, app: App{Key: "swarm:web", State: StateFailed, CPUPercent: 0, RestartCount: 7, ImageID: "broken"}}
	app := merge([]container{failed, running(1, HealthHealthy), running(2, HealthUnhealthy)})
	if app.State != StateRunning || app.Instances != 2 || app.Health != HealthUnhealthy || app.CPUPercent != 20 || app.MemoryBytes != 10 || app.RestartCount != 2 || len(app.Ports) != 1 || app.ImageID == "broken" {
		t.Fatalf("%+v", app)
	}
	older := container{created: 1, app: App{State: StateFinished}}
	if app := merge([]container{older, failed}); app.State != StateFailed || app.Instances != 0 {
		t.Fatalf("the newest stopped container decides: %+v", app)
	}
}

func TestCustomStopSignals(t *testing.T) {
	for _, test := range []struct{ image, sent, want string }{
		{"SIGUSR1", "10", EventStopped}, {"USR1", "10", EventStopped}, {"10", "10", EventStopped}, {"SIGRTMIN+3", "37", EventStopped}, {"sigabrt", "6", EventStopped},
		{"", "10", EventCrashed}, {"SIGQUIT", "10", EventCrashed}, {"nonsense", "10", EventCrashed}, {"", "", EventCrashed}, {"nonsense", "", EventCrashed},
	} {
		c := newClassifier(fakeFacts{signal: test.image})
		c.feed(testEvent(1, "kill", map[string]string{"name": "web", "signal": test.sent}))
		if got := c.feed(testEvent(2, "die", map[string]string{"name": "web", "exitCode": "1"})); got[0].Type != test.want {
			t.Errorf("image uses %q, sent %q: %s", test.image, test.sent, got[0].Type)
		}
	}
}

func TestRepeatedMemoryKillsAreReported(t *testing.T) {
	c := newClassifier(fakeFacts{})
	start := time.Now()
	reports := 0
	for second := range 3600 { // A worker dies every other second for an hour.
		now := start.Add(time.Duration(second) * time.Second)
		if second%2 == 0 {
			c.feed(testEvent(now.UnixNano(), "oom", map[string]string{"name": "pool"}))
		}
		reports += len(c.settle(now))
	}
	if reports < 50 || reports > 60 {
		t.Fatalf("%d reports in an hour", reports)
	}
	// Known only after the exit, it is not a second problem.
	c = newClassifier(fakeFacts{})
	if got := c.feed(testEvent(1, "die", map[string]string{"name": "web", "exitCode": "137"})); len(got) != 0 {
		t.Fatalf("a kill is reported before its reason can arrive: %+v", got)
	}
	if got := c.feed(testEvent(2, "oom", map[string]string{"name": "web"})); len(got) != 1 || got[0].Type != EventCrashed || !got[0].OOM {
		t.Fatal(got)
	}
	if got := c.settle(start); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAKillWithoutAReasonIsStillReported(t *testing.T) {
	die := func(c *classifier) []Event {
		return c.feed(testEvent(1, "die", map[string]string{"name": "web", "exitCode": "137"}))
	}
	for name, test := range map[string]struct {
		flagged bool // Docker's flag, once it is set.
		next    string
		want    string
	}{
		"nothing follows":   {false, "", "crashed false"},
		"flag set later":    {true, "", "crashed true"},
		"restarted at once": {false, "start", "crashed false"},
		"removed at once":   {false, "destroy", "crashed false"},
	} {
		oom := map[string]bool{}
		c := newClassifier(fakeFacts{oom: oom})
		if got := die(c); len(got) != 0 {
			t.Fatal(got)
		}
		oom["aaaaaaaaaaaa"] = test.flagged
		var got []Event
		if test.next != "" {
			got = c.feed(testEvent(2, test.next, map[string]string{"name": "web"}))
		}
		got = append(got, c.settle(time.Unix(0, 1).Add(lateOOM))...)
		if len(got) != 1 || fmt.Sprint(got[0].Type, " ", got[0].OOM) != test.want {
			t.Errorf("%s: %+v, want %s", name, got, test.want)
		}
	}
}

func TestRemovedContainersAreForgotten(t *testing.T) {
	images := map[string]string{}
	c := newClassifier(fakeFacts{images: images})
	feed := func(n int, name, action string) []Event {
		e := testEvent(int64(n), action, map[string]string{"name": name, "exitCode": "0"})
		e.Actor.ID = fmt.Sprintf("%012x", n)
		images[e.Actor.ID] = fmt.Sprint("image", n)
		return c.feed(e)
	}
	feed(1, "web", "start")
	for n := 2; n < 20000; n++ {
		name := fmt.Sprint("ci-", n)
		feed(n, name, "start")
		feed(n, name, "die")
		feed(n, name, "destroy")
	}
	if len(c.images) > maxImages+1 || len(c.runs) != 1 {
		t.Fatalf("remembers %d images and %d containers", len(c.images), len(c.runs))
	}
	// A running app is not forgotten, so its next deploy is recognized.
	if got := feed(30000, "web", "start"); got[0].Type != EventDeployed {
		t.Fatal(got)
	}
}
