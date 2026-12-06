package work

import (
	"bytes"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/google/uuid"
)

// Repeating BeginExport with the pull's operation answers the same export and
// changes nothing on the executor, whether the pull is begun and unclaimed or
// claimed. A claim whose reply was lost is the claimed state here: the
// executor cannot see the loss. Home relies on this to ask an executor it
// re-records whether it holds a pull, before it claims anything there.
func TestRepeatingBeginExportChangesNothing(t *testing.T) {
	c, p := fixture(t)
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	q := Submit{RequestID: uuid.NewString(), Repository: repositorySproozi, Harness: harness.NativeCodex,
		Executor: executorKubernetes, Task: fixtureTask}
	v, err := submitRetained(t, o, CallerHome, q)
	if err != nil {
		t.Fatal(err)
	}
	waitPhase(t, o, v.ID, phaseRetained)
	op := uuid.NewString()
	if _, err = o.BeginExport(t.Context(), v.ID, op); err != nil {
		t.Fatal(err)
	}
	repeat := func(state string, phase Phase, claimed bool) {
		t.Helper()
		before, err := o.readRecord(v.ID)
		if err != nil {
			t.Fatal(err)
		}
		again, err := o.BeginExport(t.Context(), v.ID, op)
		if err != nil || again.ID != v.ID || again.OperationID != op || again.Claimed != claimed {
			t.Fatalf("%s: BeginExport repeated: %+v %v", state, again, err)
		}
		after, err := o.readRecord(v.ID)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("%s: BeginExport repeated changed the record:\n%s\n%s", state, before, after)
		}
		if listed, err := o.Info(t.Context(), v.ID); err != nil || listed.Phase != phase {
			t.Fatalf("%s: phase %+v %v", state, listed, err)
		}
	}
	repeat("begun", PhaseExporting, false)
	if _, err = o.Claim(t.Context(), v.ID, op, p.meta.SHA256); err != nil {
		t.Fatal(err)
	}
	repeat("claimed", PhasePulled, true)
}
