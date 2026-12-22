package placement

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
)

// exitStatus is an exec whose command ended with that code, as the
// Kubernetes exec reports it (k8s.io/client-go/util/exec.CodeExitError).
type exitStatus int

func (e exitStatus) Error() string {
	return fmt.Sprintf("command terminated with exit code %d", int(e))
}
func (e exitStatus) ExitStatus() int { return int(e) }

// What the helper's exit code makes the Kubernetes stop of an exited visit
// keep: a refused state, a helper that knows neither this release's capture nor an
// earlier one's, and one killed twice keep what the visit started from, once and
// logged. A capture the helper could not carry out fails the stop, and its retry
// captures.
func TestKubernetesStopReadsTheCaptureHelpersExitCode(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		code     int
		fallBack bool
		captures int
	}{
		{"state refused", checkpoint.ExitStateRefused, true, 1},
		{"could not be carried out", checkpoint.ExitCaptureFailed, false, 0},
		// Exit 1 from a try is a failure like any other: the stop fails, and its retry
		// captures. Only the helper's own answer makes it an earlier one.
		{"exit 1", 1, false, 0},
		{"helper killed every time", 137, true, 11},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			p, kube, e, l, data := setup(t)
			var log bytes.Buffer
			p.config.Log = &log
			i := activeVisit(t, p, l, data)
			work, meta := cachedFixtureArtifact(t, harness.NativeCodex, "work of this visit\n")
			e.data, e.captureExit = work, test.code
			endNative(t, p, kube, l, 1)
			e.logs = exitedReport(1, "")
			stopped, err := p.Stop(t.Context(), l, i)
			if !test.fallBack {
				if err == nil {
					t.Fatalf("exit code %d kept what the visit started from", test.code)
				}
				e.captureExit = 0
				stopped, err = p.Stop(t.Context(), l, i)
				if err != nil || stopped.CheckpointDigest != meta.SHA256 || log.Len() != 0 {
					t.Fatalf("retry: digest %q, log %q: %v", stopped.CheckpointDigest, log.String(), err)
				}
				return
			}
			if err != nil || stopped.CheckpointDigest != l.CheckpointDigest || stopped.Exit == nil || e.captures != test.captures ||
				!strings.Contains(log.String(), "Discarded the captured state of stopped visit "+l.AllocationID) {
				t.Fatalf("fallback: digest %q, %d captures, log %q: %v", stopped.CheckpointDigest, e.captures, log.String(), err)
			}
			e.captureExit = 0
			if again, err := p.Stop(t.Context(), l, i); err != nil || again.CheckpointDigest != l.CheckpointDigest || e.captures != test.captures {
				t.Fatalf("stop replay: digest %q, %d captures: %v", again.CheckpointDigest, e.captures, err)
			}
		})
	}
}

// A helper that is killed each time it captures ends the session: the stop says
// that the work is lost.
func TestStopThatCannotSaveEndsWithTheLossReported(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	i := activeVisit(t, p, l, data)
	e.captureExit = 137
	for range 2 {
		stopped, err := p.Stop(t.Context(), l, i)
		if err != nil || stopped.CheckpointDigest != l.CheckpointDigest || !stopped.Exit.Stopped() || stopped.Exit.Lost != session.LostAll {
			t.Fatalf("stop: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
		}
	}
}
