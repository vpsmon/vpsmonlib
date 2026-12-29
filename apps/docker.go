package apps

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultDockerSocket = "/var/run/docker.sock"

	requestTimeout   = 10 * time.Second
	snapshotTimeout  = 40 * time.Second
	maxResponseBytes = 256 << 20 // Read as a stream; see picker.
	maxContainers    = 200
	parallelRequests = 4
)

var (
	// ErrUnavailable means Docker is not installed, not running or not accessible.
	ErrUnavailable = errors.New("docker is unavailable")
	errNotFound    = errors.New("container no longer exists")
	containerID    = regexp.MustCompile(`^[a-f0-9]{12,64}$`)
)

// Docker reads from the Docker Engine API. Create it with NewDocker.
type Docker struct {
	client *http.Client

	mu       sync.Mutex
	outcomes map[string]string    // How each container last ended, from Watch.
	previous map[string]cpuSample // CPU counters from the last snapshot, by container.
	seen     map[string]string    // Images from the last snapshot, by app key.

	events *classifier // Used only by Watch, and kept when it reconnects.
}

type cpuSample struct{ container, system uint64 }

func NewDocker(socket string) *Docker {
	return &Docker{
		previous: map[string]cpuSample{}, seen: map[string]string{}, outcomes: map[string]string{},
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if err := wouldStartDocker(ctx); err != nil {
					return nil, err
				}
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
			},
			// Each new connection asks systemd first, so do not open many at once.
			MaxConnsPerHost: 2 * parallelRequests, MaxIdleConnsPerHost: parallelRequests, IdleConnTimeout: time.Minute,
		}},
	}
}

// open sends the only kind of request this package makes. Paths without a version
// use the newest API of whichever Docker is installed.
func (d *Docker) open(ctx context.Context, path string, query url.Values) (io.ReadCloser, error) {
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			return nil, errNotFound
		}
		return nil, fmt.Errorf("docker returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

func (d *Docker) read(ctx context.Context, path string, query url.Values, want fields, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	body, err := d.open(ctx, path, query)
	if err != nil {
		return err
	}
	defer body.Close()
	return newPicker(io.LimitReader(body, maxResponseBytes)).next(want, out)
}

type container struct {
	app     App
	id      string
	created int64
	waiting bool // Created but never started.
}

func (c container) active() bool {
	return c.app.State == StateRunning || c.app.State == StateRestarting
}

type listed struct {
	ID      string   `json:"Id"`
	Names   []string `json:"Names"`
	Image   string   `json:"Image"`
	ImageID string   `json:"ImageID"`
	Created int64    `json:"Created"`
	Labels  labels   `json:"Labels"`
	State   string   `json:"State"`
	Status  string   `json:"Status"` // Such as "Up 2 hours (unhealthy)" or "Exited (137) 3 minutes ago".
	Ports   []struct {
		IP         string `json:"IP"`
		PublicPort uint16 `json:"PublicPort"`
		Type       string `json:"Type"`
	} `json:"Ports"`
}

var listFields = fields{
	"Id": nil, "Names": {}, "Image": nil, "ImageID": nil, "Created": nil, "State": nil, "Status": nil,
	"Labels": withLabels(fields{}), "Ports": {"IP": nil, "PublicPort": nil, "Type": nil},
}

type inspected struct {
	Image        string `json:"Image"`
	RestartCount int    `json:"RestartCount"`
	State        struct {
		OOMKilled bool   `json:"OOMKilled"`
		ExitCode  int    `json:"ExitCode"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	HostConfig struct {
		Memory uint64 `json:"Memory"`
	} `json:"HostConfig"`
	Config struct {
		StopSignal string `json:"StopSignal"`
	} `json:"Config"`
}

// inspectFields must never gain Config.Env, Config.Cmd, Args or whole labels.
var inspectFields = fields{
	"Image": nil, "RestartCount": nil, "HostConfig": {"Memory": nil}, "Config": {"StopSignal": nil},
	"State": {"OOMKilled": nil, "ExitCode": nil, "StartedAt": nil, "Health": {"Status": nil}},
}

type stats struct {
	CPU struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage uint64 `json:"usage"`
		Stats struct {
			InactiveFile      uint64 `json:"inactive_file"`
			TotalInactiveFile uint64 `json:"total_inactive_file"` // cgroup v1
		} `json:"stats"`
	} `json:"memory_stats"`
}

var statsFields = fields{
	"cpu_stats":    {"cpu_usage": {"total_usage": nil}, "system_cpu_usage": nil},
	"memory_stats": {"usage": nil, "stats": {"inactive_file": nil, "total_inactive_file": nil}},
}

// Apps lists every container app, running ones first. CPU usage is measured
// between two calls, so the first call reports none.
func (d *Docker) Apps(ctx context.Context) ([]App, error) {
	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	// Ask for the running ones on their own, so that no number of leftovers can push
	// them out of the answer.
	var list, all []listed
	if err := d.read(ctx, "/containers/json", nil, listFields, &list); err != nil {
		return nil, err
	}
	if err := d.read(ctx, "/containers/json", url.Values{"all": {"1"}}, listFields, &all); err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, c := range list {
		running[c.ID] = true
	}
	list = append(list, slices.DeleteFunc(all, func(c listed) bool { return running[c.ID] })...)
	list = slices.DeleteFunc(list, func(c listed) bool { return c.Labels.oneOff() || !containerID.MatchString(c.ID) })
	// Bound the work on a server with many leftovers, keeping what runs.
	slices.SortStableFunc(list, func(a, b listed) int {
		if (a.State == "running") != (b.State == "running") {
			if a.State == "running" {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.Created, a.Created)
	})
	list = list[:min(len(list), maxContainers)]

	containers := make([]container, len(list))
	samples := make([]cpuSample, len(list))
	var group sync.WaitGroup
	slots := make(chan struct{}, parallelRequests)
	for i := range list {
		group.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; group.Done() }()
			containers[i], samples[i] = d.describe(ctx, list[i])
		}()
	}
	group.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	current := make(map[string]cpuSample, len(list))
	byKey := map[string][]container{}
	for i, c := range containers {
		if c.id == "" {
			continue // Removed since it was listed.
		}
		if now := samples[i]; now.system > 0 {
			if before, ok := d.previous[c.id]; ok && now.system > before.system && now.container >= before.container {
				c.app.CPUPercent = min(100, 100*float64(now.container-before.container)/float64(now.system-before.system))
			}
			current[c.id] = now
		}
		byKey[c.app.Key] = append(byKey[c.app.Key], c)
	}
	d.previous = current
	result := make([]App, 0, len(byKey))
	clear(d.seen)
	for _, group := range byKey {
		app := merge(group)
		d.seen[app.Key] = app.ImageID
		result = append(result, app)
	}
	slices.SortFunc(result, func(a, b App) int {
		if (a.Instances > 0) != (b.Instances > 0) {
			return cmp.Compare(b.Instances, a.Instances)
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return result, nil
}

func (d *Docker) describe(ctx context.Context, c listed) (container, cpuSample) {
	var details inspected
	err := d.read(ctx, "/containers/"+c.ID+"/json", nil, inspectFields, &details)
	if errors.Is(err, errNotFound) {
		return container{}, cpuSample{} // Removed since it was listed.
	}
	complete := err == nil
	if !complete {
		// Docker is slow or this container is stuck. It still exists, and the list
		// says enough to keep showing it.
		if match := exitedStatus.FindStringSubmatch(c.Status); match != nil {
			details.State.ExitCode, _ = strconv.Atoi(match[1])
		}
	}
	key, name, project := c.Labels.identity(ownName(c.Names))
	d.mu.Lock()
	outcome := d.outcomes[c.ID]
	d.mu.Unlock()
	app := App{
		Key: key, Kind: KindContainer, Name: name, Project: project, Image: short(c.Image), ImageID: short(c.ImageID),
		State: containerState(c.State, details.State.ExitCode, details.State.OOMKilled, outcome), Health: HealthNone,
		RestartCount: details.RestartCount, MemoryLimitBytes: details.HostConfig.Memory,
	}
	health := ""
	if details.State.Health != nil {
		health = details.State.Health.Status
	} else if match := healthStatus.FindStringSubmatch(c.Status); match != nil {
		health = strings.TrimPrefix(match[1], "health: ")
	}
	switch health {
	case HealthHealthy, HealthUnhealthy, HealthStarting:
		app.Health = health
	}
	for _, port := range c.Ports {
		if port.PublicPort != 0 {
			app.Ports = append(app.Ports, Port{HostIP: short(port.IP), HostPort: port.PublicPort, Protocol: short(port.Type)})
		}
	}
	var sample cpuSample
	if app.State == StateRunning && complete {
		if started, err := time.Parse(time.RFC3339Nano, details.State.StartedAt); err == nil {
			app.StartedAt = started.UTC()
		}
		var usage stats
		if d.read(ctx, "/containers/"+c.ID+"/stats", url.Values{"stream": {"0"}, "one-shot": {"1"}}, statsFields, &usage) == nil {
			sample = cpuSample{usage.CPU.Usage.Total, usage.CPU.System}
			cache := max(usage.Memory.Stats.InactiveFile, usage.Memory.Stats.TotalInactiveFile)
			app.MemoryBytes = usage.Memory.Usage - min(cache, usage.Memory.Usage)
		}
	}
	return container{app: app, id: c.ID, created: c.Created, waiting: c.State == "created" && details.State.ExitCode == 0}, sample
}

var (
	exitedStatus = regexp.MustCompile(`^Exited \((\d+)\)`)
	healthStatus = regexp.MustCompile(`\((healthy|unhealthy|health: starting)\)$`)
)

// ownName skips the aliases that a legacy --link adds, such as "/app/db".
func ownName(names []string) string {
	for _, name := range names {
		if !strings.Contains(strings.TrimPrefix(name, "/"), "/") {
			return name
		}
	}
	return ""
}

// containerState describes a container found at rest. What Watch saw decides, so
// that the state agrees with the reported events. Without that, 137 and 143 most
// likely mean that somebody stopped it, unless Docker says it ran out of memory.
func containerState(state string, exitCode int, oomKilled bool, outcome string) string {
	switch state {
	case "running":
		return StateRunning
	case "restarting":
		return StateRestarting
	case "created":
		if exitCode != 0 { // It could not start: a wrong command or a used port.
			return StateFailed
		}
		return StateStopped
	case "exited":
		switch outcome {
		case EventStopped:
			return StateStopped
		case EventFinished:
			return StateFinished
		case EventCrashed:
			return StateFailed
		}
		switch {
		case exitCode == 0:
			return StateFinished
		case !oomKilled && (exitCode == 137 || exitCode == 143):
			return StateStopped
		}
		return StateFailed
	case "dead":
		return StateFailed
	}
	return StateStopped // paused or removing
}

// Watch reports events from since until ctx ends or the connection breaks, and
// returns the time to continue from. Events at exactly that time can repeat with
// the same ID. Call Apps first, so that a deploy is told apart from a start. Only
// one Watch may run at a time.
func (d *Docker) Watch(ctx context.Context, since time.Time, report func(Event)) (time.Time, error) {
	filters, _ := json.Marshal(map[string][]string{
		"type": {"container"}, "event": {"start", "die", "kill", "stop", "oom", "health_status", "destroy"},
	})
	query := url.Values{"filters": {string(filters)}}
	if !since.IsZero() {
		query.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	body, err := d.open(ctx, "/events", query)
	if err != nil {
		return since, err
	}
	defer body.Close()

	if d.events == nil {
		d.events = newClassifier(nil)
		d.mu.Lock()
		for key, image := range d.seen {
			d.events.images[key] = knownImage{id: image}
		}
		d.mu.Unlock()
	}
	c := d.events
	c.facts = lookup{ctx, d}

	incoming := make(chan dockerEvent)
	failed := make(chan error, 1)
	go func() {
		stream := newPicker(body)
		for {
			var e dockerEvent
			if err := stream.next(eventFields, &e); err != nil {
				failed <- err
				return
			}
			select {
			case incoming <- e:
			case <-ctx.Done():
				failed <- ctx.Err()
				return
			}
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var events []Event
		select {
		case <-ctx.Done():
			return since, ctx.Err()
		case err := <-failed:
			return since, fmt.Errorf("%w: event stream ended: %w", ErrUnavailable, err)
		case now := <-ticker.C:
			events = c.settle(now)
		case e := <-incoming:
			events = c.feed(e)
			d.remember(e.Actor.ID, c.runs[e.Actor.ID])
			if at := time.Unix(0, e.TimeNano); at.After(since) {
				since = at
			}
		}
		for _, event := range events {
			report(event)
		}
	}
}

// remember shares how a container ended with Apps.
func (d *Docker) remember(id string, current *run) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if current == nil || current.outcome == "" {
		delete(d.outcomes, id)
	} else {
		d.outcomes[id] = current.outcome
	}
}

// lookup answers the classifier from the Docker API.
type lookup struct {
	ctx    context.Context
	docker *Docker
}

func (l lookup) inspect(id string) (details inspected) {
	if containerID.MatchString(id) {
		_ = l.docker.read(l.ctx, "/containers/"+id+"/json", nil, inspectFields, &details)
	}
	return details
}
func (l lookup) imageID(id string) string    { return short(l.inspect(id).Image) }
func (l lookup) stopSignal(id string) string { return l.inspect(id).Config.StopSignal }
func (l lookup) oomKilled(id string) bool    { return l.inspect(id).State.OOMKilled }

// Logs returns the redacted end of one container's output.
func (d *Docker) Logs(ctx context.Context, id string) (string, error) {
	if !containerID.MatchString(id) {
		return "", errors.New("invalid container ID")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	body, err := d.open(ctx, "/containers/"+id+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(logLines)}})
	if err != nil {
		return "", err
	}
	defer body.Close()
	return readLog(body)
}
