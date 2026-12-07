package session

import (
	"testing"

	"github.com/google/uuid"
)

func TestFinalizeRecoversStopWithoutPreparingDestination(t *testing.T) {
	t.Parallel()
	c, _, local, remote, start := setup(t)
	id := start.Source.ExecutionID
	if _, err := c.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
		t.Fatal(err)
	}
	prepared := local.prepared + remote.prepared
	op := uuid.NewString()
	remote.lostStop = true
	r, err := c.Finalize(t.Context(), id, op)
	if err == nil || r.Phase != PhaseUnknownStop || r.PendingOperation != op {
		t.Fatalf("lost stop did not retain finalization: %+v %v", r, err)
	}
	r, err = c.Recover(t.Context(), id)
	if err != nil || r.Phase != PhaseIdle || r.Active != nil || r.PendingOperation != "" || !r.Operations[len(r.Operations)-1].Finalize {
		t.Fatalf("recover did not finish stopped execution: %+v %v", r, err)
	}
	if local.prepared+remote.prepared != prepared || len(r.Visits) != 2 || r.Remaining[testCapability].Units.Value != afterVisitUnits {
		t.Fatalf("finalization prepared writer or changed charges: %+v", r)
	}
	replay, err := c.Finalize(t.Context(), id, op)
	if err != nil || replay.Remaining[testCapability].Units.Value != afterVisitUnits || remote.stopped != 1 {
		t.Fatalf("finalization double-charged: %+v %v", replay, err)
	}
	if _, err = c.Move(t.Context(), id, op, testLocal); err == nil {
		t.Fatal("stop operation reinterpreted as a move")
	}
}

func TestFinalizeMissingAccountingRetainsAllocation(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	if _, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote); err != nil {
		t.Fatal(err)
	}
	remote.missingUsage = true
	r, err := c.Finalize(t.Context(), start.Source.ExecutionID, uuid.NewString())
	if err == nil || r.Phase != PhaseUnknownUsage || r.Active == nil || r.Remaining[testCapability].Units.Value != afterSeedUnits {
		t.Fatalf("unknown accounting refunded capacity: %+v %v", r, err)
	}
}

// A stop of an idle execution has nothing to stop and records nothing, so
// any number of them succeed and leave the operations for moves.
func TestStopOfAnIdleExecutionRecordsNothing(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	id := start.Source.ExecutionID
	before, err := c.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	for stops := 1; stops <= maxOperations; stops++ {
		r, err := c.Finalize(t.Context(), id, uuid.NewString())
		if err != nil || r.Phase != PhaseIdle {
			t.Fatalf("stop %d of an idle execution: %s %v", stops, r.Phase, err)
		}
	}
	if after, err := c.Inspect(id); err != nil || len(after.Operations) != len(before.Operations) {
		t.Fatalf("stops of an idle execution recorded %d operations: %v", len(after.Operations)-len(before.Operations), err)
	}
	if _, err = c.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
		t.Fatalf("move after stops of an idle execution: %v", err)
	}
}
