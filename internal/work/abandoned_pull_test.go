package work

import (
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session/profile"
)

// A pull whose operation was lost, because the machine that began it was
// lost or no longer holds it, never strands the session as exporting: a
// pull with a new operation replaces the unclaimed one, and only that
// operation can claim it. A repeat of the current operation is the same
// pull, and a claimed session is never pulled again.
func TestANewPullReplacesAnUnclaimedOne(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := submit(t, o)
	waitPhase(t, o, v.ID, phaseRetained)
	lost, current := uuid.NewString(), uuid.NewString()
	if _, err := o.BeginExport(t.Context(), v.ID, lost); err != nil {
		t.Fatal(err)
	}
	if _, err := o.BeginExport(t.Context(), v.ID, current); err != nil {
		t.Fatalf("a pull with a new operation could not replace an unclaimed one: %v", err)
	}
	if again, err := o.BeginExport(t.Context(), v.ID, current); err != nil || again.OperationID != current {
		t.Fatalf("repeating the current pull: %+v %v", again, err)
	}
	if info, err := o.Info(t.Context(), v.ID); err != nil || info.Phase != PhaseExporting {
		t.Fatalf("after the new pull began: %+v %v", info, err)
	}
	if _, err := o.Claim(t.Context(), v.ID, lost, p.meta.SHA256); OutcomeCode(err) != profile.CodeConflict {
		t.Fatalf("the replaced pull claimed the session: %v", err)
	}
	if claimed, err := o.Claim(t.Context(), v.ID, current, p.meta.SHA256); err != nil || !claimed.Claimed {
		t.Fatalf("the current pull could not claim the session: %+v %v", claimed, err)
	}
	if _, err := o.BeginExport(t.Context(), v.ID, uuid.NewString()); OutcomeCode(err) != profile.CodeConflict {
		t.Fatalf("a claimed session was pulled again: %v", err)
	}
	if _, err := o.BeginExport(t.Context(), v.ID, lost); OutcomeCode(err) != profile.CodeConflict {
		t.Fatalf("the replaced pull began again after the claim: %v", err)
	}
}
