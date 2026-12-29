package apps

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// systemdRuns is a variable for tests.
var systemdRuns = func() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil
}

// wouldStartDocker keeps this package from undoing "systemctl stop docker". Where
// systemd listens on Docker's socket, as on Debian and Ubuntu, it starts Docker for
// whoever connects. That includes a connection made while Docker is still stopping,
// so it has to be asked before each one.
func wouldStartDocker(ctx context.Context) error {
	if !systemdRuns() {
		return nil
	}
	out, err := runCommand(ctx, maxCommandBytes, "systemctl", "show", "--no-pager", "-p", "Id,ActiveState", "--", "docker.socket", "docker.service")
	if err != nil {
		return err
	}
	return activationError(string(out))
}

func activationError(output string) error {
	states := map[string]string{}
	for block := range strings.SplitSeq(output, "\n\n") {
		var id, state string
		for line := range strings.Lines(block) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch name {
			case "Id":
				id = value
			case "ActiveState":
				state = value
			}
		}
		states[id] = state
	}
	if state := states["docker.service"]; states["docker.socket"] == "active" && state != "active" && state != "reloading" {
		return fmt.Errorf("docker.service is %s", state)
	}
	return nil
}
