package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeDocker answers like the Docker Engine API on a Unix socket.
type fakeDocker struct {
	*Docker
	list     []map[string]any
	inspect  map[string]any // By container ID. An int is an error status, a duration a delay.
	requests []string
	events   func(w http.ResponseWriter, r *http.Request)
}

func newFakeDocker(t *testing.T) *fakeDocker {
	t.Helper()
	f := &fakeDocker{inspect: map[string]any{}}
	directory, err := os.MkdirTemp("/tmp", "apps") // Socket paths must be short.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	socket := filepath.Join(directory, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("sent %s %s", r.Method, r.URL)
		}
		switch parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); {
		case r.URL.Path == "/containers/json":
			list := f.list
			if r.URL.Query().Get("all") != "1" {
				list = slices.DeleteFunc(slices.Clone(list), func(c map[string]any) bool { return c["State"] != "running" })
			}
			json.NewEncoder(w).Encode(list)
		case r.URL.Path == "/events":
			f.events(w, r)
		case len(parts) == 3 && parts[2] == "json":
			switch answer := f.inspect[parts[1]].(type) {
			case int:
				http.Error(w, "{}", answer)
			case nil:
				http.NotFound(w, r)
			default:
				json.NewEncoder(w).Encode(answer)
			}
		case len(parts) == 3 && parts[2] == "stats":
			io.WriteString(w, `{"cpu_stats":{"cpu_usage":{"total_usage":1},"system_cpu_usage":2},"memory_stats":{"usage":100,"stats":{"inactive_file":40}}}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	f.Docker = NewDocker(socket)
	return f
}

func id(n int) string { return fmt.Sprintf("%064x", n) }

func (f *fakeDocker) add(n int, name, state, status string, exitCode int, more map[string]any) {
	labels, _ := more["labels"].(map[string]string)
	f.list = append(f.list, map[string]any{"Id": id(n), "Names": []string{"/" + name}, "Image": "web:1", "ImageID": "sha256:one", "Created": n, "State": state, "Status": status, "Labels": labels})
	f.inspect[id(n)] = map[string]any{"Image": "sha256:one", "State": map[string]any{"ExitCode": exitCode, "OOMKilled": more["oom"] == true, "StartedAt": "2026-12-29T09:00:00.5Z"}, "Config": map[string]any{"Env": []string{"SECRET=topsecret"}, "StopSignal": "SIGQUIT"}}
}

func (f *fakeDocker) states(t *testing.T) map[string]string {
	t.Helper()
	apps, err := f.Apps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]string{}
	for _, app := range apps {
		result[app.Key] = app.State
	}
	return result
}

func TestAContainerDockerCannotDescribeIsStillListed(t *testing.T) {
	f := newFakeDocker(t)
	f.add(1, "fine", "running", "Up 2 hours", 0, nil)
	f.add(2, "stuck", "running", "Up 2 hours (unhealthy)", 0, nil)
	f.add(3, "broken", "exited", "Exited (3) 5 minutes ago", 0, nil)
	f.add(4, "removed", "running", "Up 2 hours", 0, nil)
	f.inspect[id(2)], f.inspect[id(3)], f.inspect[id(4)] = 500, 500, 404
	apps, err := f.Apps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, app := range apps {
		got[app.Name] = app.State + " " + app.Health
	}
	if want := map[string]string{"fine": "running none", "stuck": "running unhealthy", "broken": "failed none"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

func TestContainerStates(t *testing.T) {
	f := newFakeDocker(t)
	swarm := map[string]any{"labels": map[string]string{"com.docker.swarm.service.name": "bad"}}
	f.add(1, "done", "exited", "", 0, nil)
	f.add(2, "stopped", "exited", "", 143, nil)
	f.add(3, "oom", "exited", "", 137, map[string]any{"oom": true})
	f.add(4, "cannot-start", "created", "", 127, nil)
	f.add(5, "new", "created", "", 0, nil)
	f.add(6, "bad.1.x", "exited", "", 7, swarm)
	f.add(7, "bad.1.y", "created", "", 0, swarm) // Swarm prepares the next one.
	f.add(8, "asked", "exited", "", 1, nil)
	f.add(9, "killed", "exited", "", 137, nil)
	f.add(10, "job-run-1", "running", "", 0, map[string]any{"labels": map[string]string{"com.docker.compose.project": "p", "com.docker.compose.service": "s", "com.docker.compose.oneoff": "True"}})
	f.add(11, "timed-out", "exited", "", 137, nil)
	f.outcomes[id(8)], f.outcomes[id(9)] = EventStopped, EventCrashed // As Watch saw them.
	want := map[string]string{
		"container:done": StateFinished, "container:stopped": StateStopped, "container:oom": StateFailed, "container:cannot-start": StateFailed,
		"container:new": StateStopped, "swarm:bad": StateFailed, "container:asked": StateStopped, "container:killed": StateFailed, "container:timed-out": StateStopped,
	}
	if got := f.states(t); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestManyPortsAndLeftoversHideNothing(t *testing.T) {
	f := newFakeDocker(t)
	f.add(1, "web", "running", "Up", 0, nil)
	f.add(2, "turn", "running", "Up", 0, nil)
	var ports []map[string]any
	for n := range 30000 {
		ports = append(ports, map[string]any{"IP": "0.0.0.0", "PublicPort": 20000 + n, "Type": "udp"})
	}
	f.list[1]["Ports"] = ports
	leftover := f.list[0]
	for n := range 30000 { // Docker lists the newest first, so these come before "web".
		old := maps.Clone(leftover)
		old["Id"], old["Names"], old["State"], old["Created"] = id(n+10), []string{fmt.Sprint("/old-", n)}, "exited", n+10
		f.list = append([]map[string]any{old}, f.list...)
	}
	apps, err := f.Apps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 || apps[0].State != StateRunning || apps[1].State != StateRunning {
		t.Fatalf("%d apps", len(apps))
	}
	for _, app := range apps {
		if app.Name == "turn" && len(app.Ports) != maxInnerItems {
			t.Errorf("%d ports", len(app.Ports))
		}
	}
}

func TestLinkAliasesAreNotNames(t *testing.T) {
	f := newFakeDocker(t)
	f.add(1, "db", "running", "Up", 0, nil)
	f.list[0]["Names"] = []string{"/app/db", "/db"}
	if got := f.states(t); got["container:db"] != StateRunning {
		t.Fatal(got)
	}
}

func TestHugeLabelsCostLittleMemory(t *testing.T) {
	// 200 MiB in one label and 30 MiB in small ones, produced while reading.
	source := io.MultiReader(
		strings.NewReader(`[{"Id":"a","Labels":{"huge":"`), io.LimitReader(repeating("label"), 200<<20),
		strings.NewReader(`",`), io.LimitReader(repeating(`"small":"label",`), 30<<20-(30<<20)%16),
		strings.NewReader(`"com.docker.compose.service":"api"}},{"Id":"b"}]`))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var list []listed
	if err := newPicker(source).next(listFields, &list); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if len(list) != 2 || list[0].Labels.ComposeService != "api" {
		t.Fatalf("%+v", list)
	}
	if held := int64(after.HeapInuse) - int64(before.HeapInuse); held > 8<<20 {
		t.Errorf("holds %d MiB", held>>20)
	}
}

func TestHugeLabelsDoNotHideOtherContainers(t *testing.T) {
	f := newFakeDocker(t)
	f.add(1, "web", "running", "Up", 0, map[string]any{"labels": map[string]string{"huge": strings.Repeat("x\\\"\n", 10<<20), "com.docker.compose.project": strings.Repeat("p", 1<<20), "com.docker.compose.service": "s"}})
	f.add(2, "other", "running", "Up", 0, nil)
	states := f.states(t)
	if len(states) != 2 {
		t.Fatalf("%d apps", len(states))
	}
	for key := range states {
		if len(key) > 450 {
			t.Errorf("a key of %d bytes", len(key))
		}
	}
}

// repeating is an endless reader of the same text.
type repeating string

func (r repeating) Read(p []byte) (int, error) {
	n := 0
	for n+len(r) <= len(p) {
		n += copy(p[n:], r)
	}
	if n == 0 {
		return 0, io.ErrShortBuffer
	}
	return n, nil
}

func TestPickerKeepsOnlyExactNames(t *testing.T) {
	const input = `{"Action":"die","extra":{"deep":[1,{"a":"}"}]},"timeNano":1798537451234567891,"Actor":{"ID":"abc","Attributes":{"exitcode":"0","EXITCODE":"0","exitCode":"3","name":"we\"b\u00e9","secret":"topsecret","signal":{"not":"text"}}}} {"Action":"next"}`
	stream := newPicker(strings.NewReader(input))
	var first, second dockerEvent
	if err := stream.next(eventFields, &first); err != nil {
		t.Fatal(err)
	}
	if a := first.Actor.Attributes; a.ExitCode != "3" || a.Name != "we\"bé" || a.Signal != "" || first.TimeNano != 1798537451234567891 {
		t.Fatalf("%+v", first)
	}
	if err := stream.next(eventFields, &second); err != nil || second.Action != "next" {
		t.Fatalf("%+v %v", second, err)
	}
	// Cutting a long string must leave valid JSON, wherever the cut falls.
	for _, unit := range []string{"a", `\"`, `\\`, `\u00e9`, "é", `\n`} {
		for shift := range 8 {
			text := strings.Repeat("x", shift) + strings.Repeat(unit, maxStringBytes)
			var out struct{ A, B string }
			if err := newPicker(strings.NewReader(`{"A":"`+text+`","skip":"`+text+`","B":"after"}`)).next(fields{"A": nil, "B": nil}, &out); err != nil || out.B != "after" || len(out.A) > 4*maxStringBytes {
				t.Fatalf("%q shifted by %d: %v", unit, shift, err)
			}
		}
	}
	for _, broken := range []string{"", "{", `{"A":`, `{"A":"x`, "[1,2", "nope"} {
		var out struct{ A string }
		if err := newPicker(strings.NewReader(broken)).next(fields{"A": nil}, &out); err == nil {
			t.Errorf("accepted %q", broken)
		}
	}
}

func TestWatchResumesAndRecognizesADeploy(t *testing.T) {
	f := newFakeDocker(t)
	f.add(1, "web", "running", "Up", 0, nil)
	if _, err := f.Apps(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.inspect[id(2)] = map[string]any{"Image": "sha256:two", "Config": map[string]any{"StopSignal": "SIGUSR1"}}
	event := func(n int, at int64, action string, attributes map[string]string) string {
		attributes["name"] = "web"
		raw, _ := json.Marshal(map[string]any{"Action": action, "timeNano": at, "Actor": map[string]any{"ID": id(n), "Attributes": attributes}})
		return string(raw) + "\n"
	}
	start := time.Now().Truncate(time.Second)
	at := func(seconds int) int64 { return start.Add(time.Duration(seconds) * time.Second).UnixNano() }
	var since []string
	f.events = func(w http.ResponseWriter, r *http.Request) {
		since = append(since, r.URL.Query().Get("since"))
		if len(since) == 1 {
			io.WriteString(w, event(2, at(1), "start", map[string]string{})+event(2, at(2), "kill", map[string]string{"signal": "10"}))
			return // The connection breaks between the signal and the exit.
		}
		io.WriteString(w, event(2, at(2), "kill", map[string]string{"signal": "10"})+event(2, at(3), "die", map[string]string{"exitCode": "9"}))
	}
	var got []string
	next := start
	for range 2 {
		var err error
		if next, err = f.Watch(t.Context(), next, func(e Event) { got = append(got, e.Type) }); err == nil {
			t.Fatal("a broken connection must be reported")
		}
	}
	if want := []string{EventDeployed, EventStopped}; !slices.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
	if want := []string{fmt.Sprintf("%d.000000000", start.Unix()), fmt.Sprintf("%d.000000000", start.Unix()+2)}; !slices.Equal(since, want) {
		t.Errorf("since %v, want %v", since, want)
	}
	if f.outcomes[id(2)] != EventStopped {
		t.Errorf("Apps does not learn how it ended: %v", f.outcomes)
	}
}

func TestWatchEndsWithItsContext(t *testing.T) {
	f := newFakeDocker(t)
	f.events = func(w http.ResponseWriter, r *http.Request) { w.(http.Flusher).Flush(); <-r.Context().Done() }
	before := runtime.NumGoroutine()
	for range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		f.Watch(ctx, time.Now(), func(Event) {})
		cancel()
	}
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+10 {
		t.Fatalf("%d goroutines became %d", before, after)
	}
}
