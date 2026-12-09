package home

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
)

// A stop of a stopped session changes nothing, so it keeps at most one
// operation, the latest: the session's bounded operation list never fills
// however often it is stopped, and a retried stop whose reply was lost gets
// the same answer.
func TestStopOfAStoppedSessionKeepsOneOperation(t *testing.T) {
	t.Parallel()
	s, _, source := importedFixture(t)
	id := source.export.ID
	if _, err := s.Pull(t.Context(), id, source.export.OperationID, testRemote); err != nil {
		t.Fatal(err)
	}
	before, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	retried := uuid.NewString()
	first, err := s.Stop(t.Context(), id, retried)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1100 {
		if _, err = s.Stop(t.Context(), id, uuid.NewString()); err != nil {
			t.Fatalf("stop %d of a stopped session: %v", i+2, err)
		}
	}
	again, err := s.Stop(t.Context(), id, retried)
	if err != nil || !reflect.DeepEqual(again, first) {
		t.Fatalf("retried stop answered %+v, %v; first answered %+v", again, err, first)
	}
	after, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	if added := len(after.Operations) - len(before.Operations); added > 1 {
		t.Fatalf("stops of a stopped session kept %d operations", added)
	}
}

// Only the latest stop of a stopped session is known after a resume: its
// replay is refused, while an earlier one it replaced is a new stop of the
// resumed session. A stop that stopped the session is never replaced.
func TestOnlyTheLatestStopOfAStoppedSessionIsKnownAfterAResume(t *testing.T) {
	t.Parallel()
	s, _, source := importedFixture(t)
	id := source.export.ID
	if _, err := s.Pull(t.Context(), id, source.export.OperationID, testRemote); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	stopped := uuid.NewString()
	if _, err := s.Stop(t.Context(), id, stopped); err != nil {
		t.Fatal(err)
	}
	earlier, latest := uuid.NewString(), uuid.NewString()
	for _, operation := range []string{earlier, latest} {
		if _, err := s.Stop(t.Context(), id, operation); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := s.Resume(t.Context(), id, uuid.NewString(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Stop(t.Context(), id, stopped); err == nil {
		t.Fatal("the replayed stop that stopped the session stopped the resumed one")
	}
	if _, err = s.Stop(t.Context(), id, latest); err == nil {
		t.Fatal("the latest stop of the stopped session, replayed, stopped the resumed one")
	}
	status, err := s.Stop(t.Context(), id, earlier)
	if err != nil || status.ExecutionID != resumed.ExecutionID || status.Phase != string(PhaseRetained) {
		t.Fatalf("an earlier, replaced stop answered %+v, %v", status, err)
	}
}
