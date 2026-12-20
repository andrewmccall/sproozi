package placement

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// exitStatus is an exec whose command ended with that code, as the
// Kubernetes exec reports it (k8s.io/client-go/util/exec.CodeExitError).
type exitStatus int

func (e exitStatus) Error() string {
	return fmt.Sprintf("command terminated with exit code %d", int(e))
}
func (e exitStatus) ExitStatus() int { return int(e) }

// What the helper's exit code makes the Kubernetes stop of an exited visit
// keep: a refused state, and refused files, keep what the visit started from,
// once and logged, and so does a helper killed twice. A capture the helper could
// not carry out, and code 1 from a helper older than the codes, fail the stop,
// and its retry captures.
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
		{"older helper", 1, false, 0},
		{"helper killed twice", 137, true, 2},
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
