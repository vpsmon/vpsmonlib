// Package apps reads which containers and systemd services run on a server and
// what happened to them. It only reads: Docker requests are GETs and systemd is
// queried through systemctl show.
//
// Container configuration holds secrets. Only the few fields named here are read out
// of Docker's answers, so environment variables, commands and other labels are never
// kept or returned.
package apps

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

const (
	KindContainer = "container"
	KindService   = "service"

	StateRunning    = "running"
	StateRestarting = "restarting"
	StateStopped    = "stopped"  // Stopped on purpose, or never started.
	StateFinished   = "finished" // Ended by itself without an error.
	StateFailed     = "failed"

	HealthHealthy   = "healthy"
	HealthUnhealthy = "unhealthy"
	HealthStarting  = "starting"
	HealthNone      = "none"

	EventStarted   = "started"
	EventDeployed  = "deployed" // Started from a different image than before.
	EventStopped   = "stopped"
	EventFinished  = "finished"
	EventCrashed   = "crashed"
	EventOOM       = "oom" // A process ran out of memory but the app survived.
	EventHealthy   = "healthy"
	EventUnhealthy = "unhealthy"
)

// App is one workload. Its key survives a deploy, which replaces the container.
type App struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	Image   string `json:"image,omitempty"`
	ImageID string `json:"image_id,omitempty"`
	State   string `json:"state"`
	Health  string `json:"health"`
	// Instances counts running containers that share the key.
	Instances    int       `json:"instances"`
	RestartCount int       `json:"restart_count"`
	StartedAt    time.Time `json:"started_at,omitzero"`
	// CPUPercent is a share of the whole server.
	CPUPercent       float64 `json:"cpu_percent"`
	MemoryBytes      uint64  `json:"memory_bytes"`
	MemoryLimitBytes uint64  `json:"memory_limit_bytes,omitempty"`
	Ports            []Port  `json:"ports,omitempty"`
}

type Port struct {
	HostIP   string `json:"host_ip"`
	HostPort uint16 `json:"host_port"`
	Protocol string `json:"protocol"`
}

type Event struct {
	// ID is the same every time the event is read.
	ID       string    `json:"id"`
	Key      string    `json:"key"`
	Type     string    `json:"type"`
	At       time.Time `json:"at"`
	ExitCode *int      `json:"exit_code,omitempty"`
	// OOM is set only on evidence. An exit code of 137 alone is not evidence.
	OOM     bool   `json:"oom,omitempty"`
	ImageID string `json:"image_id,omitempty"`
	// ContainerID and Unit locate the logs of this exact run.
	ContainerID string `json:"-"`
	Unit        string `json:"-"`
}

// labels are the only container labels this package reads.
type labels struct {
	SwarmService   string `json:"com.docker.swarm.service.name"`
	ComposeProject string `json:"com.docker.compose.project"`
	ComposeService string `json:"com.docker.compose.service"`
	ComposeOneOff  string `json:"com.docker.compose.oneoff"`
}

func withLabels(other fields) fields {
	for _, name := range []string{"com.docker.swarm.service.name", "com.docker.compose.project", "com.docker.compose.service", "com.docker.compose.oneoff"} {
		other[name] = nil
	}
	return other
}

// oneOff containers come from "docker compose run". They carry the service's
// labels, but a failed migration or shell is not a failure of the service.
func (l labels) oneOff() bool { return strings.EqualFold(l.ComposeOneOff, "true") }

func (l labels) identity(containerName string) (key, name, project string) {
	containerName = short(strings.TrimPrefix(containerName, "/"))
	service, project := short(l.ComposeService), short(l.ComposeProject)
	switch {
	case l.SwarmService != "":
		return "swarm:" + short(l.SwarmService), short(l.SwarmService), ""
	case project != "" && service != "":
		return "compose:" + project + "/" + service, service, project
	default:
		return "container:" + containerName, containerName, ""
	}
}

// short bounds a name without making two long ones equal.
func short(name string) string {
	const limit = 200
	if len(name) <= limit {
		return name
	}
	return strings.ToValidUTF8(name[:limit-10], "") + "#" + eventID(name)[:8]
}

// merge joins containers that share a key: replicas, and the stopped containers
// that Swarm and an interrupted deploy leave behind. Running ones decide the
// state; otherwise the newest that ever ran does, because Swarm prepares the next
// container while the last one has just failed. It expects at least one container.
func merge(containers []container) App {
	rank := func(c container) int {
		switch {
		case c.active():
			return 0
		case c.waiting:
			return 2
		}
		return 1
	}
	slices.SortStableFunc(containers, func(a, b container) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.created, a.created))
	})
	app := containers[0].app
	app.Instances = 0
	for i, c := range containers {
		if !c.active() {
			break
		}
		if c.app.State == StateRunning {
			app.Instances++
			app.State = StateRunning
		}
		if i == 0 {
			continue
		}
		app.CPUPercent += c.app.CPUPercent
		app.MemoryBytes += c.app.MemoryBytes
		app.MemoryLimitBytes += c.app.MemoryLimitBytes
		app.RestartCount += c.app.RestartCount
		if c.app.Health == HealthUnhealthy || app.Health == HealthNone {
			app.Health = c.app.Health
		}
		for _, port := range c.app.Ports {
			if !slices.Contains(app.Ports, port) {
				app.Ports = append(app.Ports, port)
			}
		}
	}
	return app
}
