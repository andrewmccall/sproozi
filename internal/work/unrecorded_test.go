package work

import (
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session"
)

// A resume interrupted between the coordinator's Create and the catalogue's
// save, then run again with a new operation (the CLI picks one per
// invocation), leaves an execution the session never recorded. Removing the
// session cancels and removes it too, so its journal does not keep naming
// the session's checkpoint, and nothing of the session stays in
// retainedBytes. The driver never drives an unrecorded execution, so it
// never ran; one made to run here is cancelled, which ends its visit, and
// removed the same way.
func TestRemoveReleasesExecutionsTheSessionNeverRecorded(t *testing.T) {
	t.Parallel()
	for _, ran := range []bool{false, true} {
		name := "never ran"
		if ran {
			name = "ran"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := fixture(t)
			o := openOwner(t, c)
			v := startInteractive(t, o, interactiveRequest())
			if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			r, err := o.read(v.ID)
			if err != nil {
				t.Fatal(err)
			}
			last, err := c.Coordinator.Inspect(r.Current)
			if err != nil {
				t.Fatal(err)
			}
			// The first write of a resume: the coordinator retains the
			// execution, and the executor stops before saving the record.
			lost, err := o.resumedExecution(r, last, uuid.NewString(), r.DeadlineChoice, false)
			if err != nil {
				t.Fatal(err)
			}
			if ran {
				if lost, err = c.Coordinator.Recover(t.Context(), lost.ID); err != nil || lost.Phase != session.PhaseActive {
					t.Fatalf("set-up: the unrecorded execution did not run: %s %v", lost.Phase, err)
				}
			}
			resumed, err := o.Resume(t.Context(), v.ID, uuid.NewString(), "")
			if err != nil {
				t.Fatal(err)
			}
			waitPhase(t, o, v.ID, phaseActive)
			if _, err = o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			if _, err = o.Remove(t.Context(), v.ID, false); err != nil {
				t.Fatalf("remove: %v", err)
			}
			assertRemoved(t, c, o, v.ID, v.ExecutionID, resumed.ExecutionID, lost.ID)
			if n, size, err := c.Coordinator.Retained(); err != nil || n != 0 || size != 0 {
				t.Fatalf("the removed session still holds %d executions, %d bytes: %v", n, size, err)
			}
			if _, err = c.Coordinator.Inspect(lost.ID); !os.IsNotExist(err) {
				t.Fatalf("unrecorded execution %s kept: %v", lost.ID, err)
			}
		})
	}
}
