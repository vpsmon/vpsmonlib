package apps

import (
	"errors"
	"testing"
)

func TestAStoppedDockerIsNotStarted(t *testing.T) {
	for _, test := range []struct {
		socket, service string
		connect         bool
	}{
		{"active", "active", true}, {"active", "reloading", true},
		{"active", "inactive", false}, {"active", "deactivating", false}, {"active", "failed", false}, {"active", "activating", false},
		// Nothing listens for Docker, so connecting cannot start it.
		{"inactive", "active", true}, {"inactive", "inactive", true},
	} {
		err := activationError("Id=docker.socket\nActiveState=" + test.socket + "\n\nId=docker.service\nActiveState=" + test.service + "\n")
		if (err == nil) != test.connect {
			t.Errorf("%+v: %v", test, err)
		}
	}
}

func TestDockerIsNotContactedWhenItsStateIsUnknown(t *testing.T) {
	t.Setenv("PATH", "")
	defer func(before func() bool) { systemdRuns = before }(systemdRuns)
	systemdRuns = func() bool { return true }
	if _, err := NewDocker("/nonexistent").Apps(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
