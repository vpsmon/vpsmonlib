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
	"sync"
	"time"
)

const (
	DefaultDockerSocket = "/var/run/docker.sock"

	requestTimeout   = 10 * time.Second
	maxResponseBytes = 8 << 20
	maxContainers    = 200
	parallelRequests = 4
)

var (
	// ErrUnavailable means Docker is not installed, not running or not accessible.
	ErrUnavailable = errors.New("docker is unavailable")
	containerID    = regexp.MustCompile(`^[a-f0-9]{12,64}$`)
)

// Docker reads from the Docker Engine API. Create it with NewDocker.
type Docker struct {
	client *http.Client

	mu       sync.Mutex
	previous map[string]cpuSample // CPU counters from the last snapshot, by container.
	seen     map[string]string    // Images from the last snapshot, by app key.

	events *classifier // Used only by Watch, and kept when it reconnects.
}

type cpuSample struct{ container, system uint64 }

func NewDocker(socket string) *Docker {
	return &Docker{
		previous: map[string]cpuSample{}, seen: map[string]string{},
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
			},
			MaxIdleConns: parallelRequests, IdleConnTimeout: time.Minute,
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
		return nil, fmt.Errorf("docker returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

func (d *Docker) read(ctx context.Context, path string, query url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	body, err := d.open(ctx, path, query)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(io.LimitReader(body, maxResponseBytes)).Decode(out)
}

type container struct {
	app     App
	id      string
	created int64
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
	Ports   []struct {
		IP         string `json:"IP"`
		PublicPort uint16 `json:"PublicPort"`
		Type       string `json:"Type"`
	} `json:"Ports"`
}

// inspected must never gain Config.Env, Config.Cmd, Args or a map of labels.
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

// Apps lists every container app, running ones first. CPU usage is measured
// between two calls, so the first call reports none.
func (d *Docker) Apps(ctx context.Context) ([]App, error) {
	var list []listed
	if err := d.read(ctx, "/containers/json", url.Values{"all": {"1"}}, &list); err != nil {
		return nil, err
	}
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
	if d.read(ctx, "/containers/"+c.ID+"/json", nil, &details) != nil {
		return container{}, cpuSample{}
	}
	name := ""
	if len(c.Names) > 0 {
		name = c.Names[0]
	}
	key, name, project := c.Labels.identity(name)
	app := App{
		Key: key, Kind: KindContainer, Name: name, Project: project, Image: c.Image, ImageID: c.ImageID,
		State: containerState(c.State, details.State.ExitCode), Health: HealthNone,
		RestartCount: details.RestartCount, MemoryLimitBytes: details.HostConfig.Memory,
	}
	if health := details.State.Health; health != nil {
		switch health.Status {
		case HealthHealthy, HealthUnhealthy, HealthStarting:
			app.Health = health.Status
		}
	}
	for _, port := range c.Ports {
		if port.PublicPort != 0 {
			app.Ports = append(app.Ports, Port{HostIP: port.IP, HostPort: port.PublicPort, Protocol: port.Type})
		}
	}
	var sample cpuSample
	if app.State == StateRunning {
		if started, err := time.Parse(time.RFC3339Nano, details.State.StartedAt); err == nil {
			app.StartedAt = started.UTC()
		}
		var usage stats
		if d.read(ctx, "/containers/"+c.ID+"/stats", url.Values{"stream": {"0"}, "one-shot": {"1"}}, &usage) == nil {
			sample = cpuSample{usage.CPU.Usage.Total, usage.CPU.System}
			cache := max(usage.Memory.Stats.InactiveFile, usage.Memory.Stats.TotalInactiveFile)
			app.MemoryBytes = usage.Memory.Usage - min(cache, usage.Memory.Usage)
		}
	}
	return container{app: app, id: c.ID, created: c.Created}, sample
}

// containerState describes a container found at rest. Without its history, 137
// and 143 most likely mean that somebody stopped it.
func containerState(state string, exitCode int) string {
	switch state {
	case "running":
		return StateRunning
	case "restarting":
		return StateRestarting
	case "exited":
		switch exitCode {
		case 0:
			return StateFinished
		case 137, 143:
			return StateStopped
		}
		return StateFailed
	case "dead":
		return StateFailed
	}
	return StateStopped // created, paused or removing
}

// Watch reports events from since until ctx ends or the connection breaks, and
// returns the time to continue from. Events at exactly that time can repeat with
// the same ID. Call Apps first, so that a deploy is told apart from a start. Only
// one Watch may run at a time.
func (d *Docker) Watch(ctx context.Context, since time.Time, report func(Event)) (time.Time, error) {
	filters, _ := json.Marshal(map[string][]string{
		"type": {"container"}, "event": {"start", "die", "kill", "oom", "health_status", "destroy"},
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
			d.events.images[key] = image
		}
		d.mu.Unlock()
	}
	c := d.events
	c.facts = lookup{ctx, d}

	incoming := make(chan dockerEvent)
	failed := make(chan error, 1)
	go func() {
		decoder := json.NewDecoder(body)
		for {
			var e dockerEvent
			if err := decoder.Decode(&e); err != nil {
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
			if at := time.Unix(0, e.TimeNano); at.After(since) {
				since = at
			}
		}
		for _, event := range events {
			report(event)
		}
	}
}

// lookup answers the classifier from the Docker API.
type lookup struct {
	ctx    context.Context
	docker *Docker
}

func (l lookup) inspect(id string) (details inspected) {
	if containerID.MatchString(id) {
		_ = l.docker.read(l.ctx, "/containers/"+id+"/json", nil, &details)
	}
	return details
}
func (l lookup) imageID(id string) string { return l.inspect(id).Image }
func (l lookup) oomKilled(id string) bool { return l.inspect(id).State.OOMKilled }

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
