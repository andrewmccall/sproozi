package home

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session"
)

// A session resumed after its installation's instructions changed runs under
// the current ones, which its launch then supplies.
func TestResumeRunsUnderTheCurrentInstructions(t *testing.T) {
	t.Parallel()
	s, _, source := importedFixture(t)
	id := source.export.ID
	if _, err := s.Pull(t.Context(), id, source.export.OperationID, testRemote); err != nil {
		t.Fatal(err)
	}
	const changed = "changed fixture instruction"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(changed)))
	s.config.Local.Instructions, s.config.Local.InstructionDigest = changed, digest
	for i := range s.stacks {
		s.stacks[i].config.Instructions, s.stacks[i].config.InstructionDigest = changed, digest
	}
	status, err := s.Resume(t.Context(), id, uuid.NewString(), nil)
	if err != nil || status.Phase != string(session.PhaseActive) {
		t.Fatalf("resume: %+v %v", status, err)
	}
	r, err := s.coordinator.Inspect(status.ExecutionID)
	if err != nil || r.Active == nil || r.Active.Launch.InstructionDigest != digest || r.Active.Launch.ThreadID != testNativeUUID {
		t.Fatalf("resumed as %+v, %v", r.Active, err)
	}
}
