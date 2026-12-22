package docker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A docker client that is held, as one stopped with SIGSTOP is, ends with the
// context of its call: a stop's bound holds whatever its client does.
func TestAHeldDockerClientEndsWithItsCall(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("no SIGSTOP")
	}
	binary := filepath.Join(testutil.PrivateDir(t), "docker")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nkill -STOP $$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(binary, fixtureDockerEndpoint(t), privateDockerConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	ended := make(chan error, 1)
	go func() { _, err := e.runCommand(ctx, nil, 4096, "version"); ended <- err }()
	select {
	case err = <-ended:
		if err == nil {
			t.Error("a held client succeeded")
		}
	case <-time.After(dockerWaitDelay + 10*time.Second):
		t.Fatal("the call outlived its context")
	}
}
