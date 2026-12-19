package docker

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// exitCoded is a docker exec whose command, the helper, ended with that code
// after writing its failure line, as the engine reports it: the
// *exec.ExitError with the command's standard error.
type exitCoded int

func (e exitCoded) Error() string {
	return fmt.Sprintf("docker fixed operation failed: exit status %d: %s fixture failure", int(e),
		checkpoint.HelperFailurePrefix)
}
func (e exitCoded) ExitCode() int { return int(e) }

// cliFailure is the docker CLI's own failure, which exits 1 without the
// helper's failure line.
type cliFailure struct{}

func (cliFailure) Error() string {
	return "docker fixed operation failed: exit status 1: Cannot connect to the Docker daemon at unix:///var/run/docker.sock"
}
func (cliFailure) ExitCode() int { return 1 }

// What the helper's exit code makes the Docker stop of an exited visit keep:
// a refused state, and code 1 from a helper older than the codes, keep what
// the visit started from, once and logged; a capture the helper could not
// carry out fails the stop, and its retry captures.
func TestDockerStopReadsTheCaptureHelpersExitCode(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		code     int
		fallBack bool
	}{
		{"state refused", checkpoint.ExitStateRefused, true},
		{"older helper", 1, true},
		{"could not be carried out", checkpoint.ExitCaptureFailed, false},
		{"helper killed twice", 137, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			p, f, l, i, data := exitedDockerVisit(t)
			var log bytes.Buffer
			p.SetLog(&log)
			f.captureExit = test.code
			stopped, err := p.Stop(t.Context(), l, i)
			if !test.fallBack {
				if err == nil {
					t.Fatal("a capture the helper could not carry out kept what the visit started from")
				}
				f.captureExit = 0
				stopped, err = p.Stop(t.Context(), l, i)
				if err != nil || !bytes.Equal(stopped.Checkpoint, data) || log.Len() != 0 {
					t.Fatalf("retry: digest %q, log %q: %v", stopped.CheckpointDigest, log.String(), err)
				}
				return
			}
			if err != nil || stopped.CheckpointDigest != "" || stopped.Exit == nil ||
				!strings.Contains(log.String(), "Discarded the captured state of stopped visit "+l.AllocationID) {
				t.Fatalf("fallback: digest %q, log %q: %v", stopped.CheckpointDigest, log.String(), err)
			}
			f.captureExit = 0
			if again, err := p.Stop(t.Context(), l, i); err != nil || again.CheckpointDigest != "" {
				t.Fatalf("stop replay: digest %q: %v", again.CheckpointDigest, err)
			}
		})
	}
}

// A stop that finds the agent container already stopped by its own quiesce,
// as when the stop that sent it lost the reply and ended before it saw the
// container stop, is a graceful stop of a harness whose state proves
// completion: the supervisor exited 0 and wrote no exit report. No exit is
// recorded, and a capture that fails is retried and keeps the conversation,
// as on Kubernetes.
func TestDockerStopAfterALostQuiesceReplyIsGraceful(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	l := fixtureLaunch(t, data)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	c := f.containers[i.ResourceUID]
	c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
	f.captureExit = checkpoint.ExitCaptureFailed
	if _, err = p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("a failed capture after a lost reply was not retried")
	}
	f.captureExit = 0
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit != nil || !bytes.Equal(stopped.Checkpoint, data) {
		t.Fatalf("lost reply: digest %q, exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
}

// The docker CLI's own failure, such as a daemon it cannot reach, also exits
// 1 but without the helper's failure line: it is not an older helper's
// refusal, so the stop fails and its retry captures the conversation.
func TestDockerCLIFailureWithCodeOneIsNotALegacyRefusal(t *testing.T) {
	t.Parallel()
	p, f, l, i, data := exitedDockerVisit(t)
	var log bytes.Buffer
	p.SetLog(&log)
	f.cliFails = true
	if _, err := p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("a docker CLI failure kept what the visit started from")
	}
	f.cliFails = false
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !bytes.Equal(stopped.Checkpoint, data) || log.Len() != 0 {
		t.Fatalf("retry: digest %q, log %q: %v", stopped.CheckpointDigest, log.String(), err)
	}
}
