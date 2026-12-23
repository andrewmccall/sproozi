package session

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// An owner repeats a start for as long as its placement says it waits, and
// through a short outage once it was seen to wait. Any other failure ends the
// wait as it always ended the request.
func TestWaitingStartsCarryOn(t *testing.T) {
	t.Parallel()
	const id = "session"
	now := time.Now()
	pending, lost := &StartPending{Reason: "no room"}, errors.New("lost")
	var w WaitingStarts
	step := func(err error, unknown bool, after time.Duration, want bool, reason string) {
		t.Helper()
		if got := w.CarryOn(id, err, unknown, now.Add(after)); got != want || w.Reason(id) != reason {
			t.Fatalf("after %s of %v: carry on %t with %q, want %t with %q", after, err, got, w.Reason(id), want, reason)
		}
	}
	step(lost, true, 0, false, "")
	step(pending, true, 0, true, "no room")
	step(lost, true, time.Hour, true, attemptFailed)
	step(lost, true, time.Hour+startPatience-1, true, attemptFailed)
	step(pending, true, time.Hour+startPatience, true, "no room")
	step(lost, true, 2*time.Hour, true, attemptFailed)
	step(lost, true, 2*time.Hour+startPatience, false, "")
	step(pending, true, 3*time.Hour, true, "no room")
	step(&StartRefused{Reason: "failed"}, false, 3*time.Hour, false, "")
	step(pending, true, 4*time.Hour, true, "no room")
	step(nil, false, 4*time.Hour, false, "")
	step(pending, true, 5*time.Hour, true, "no room")
	w.Forget(id)
	step(lost, true, 5*time.Hour, false, "")
}

// While a placement says why a prepared visit waits, a replay of its start asks
// it only to look, and does not send the checkpoint again.
func TestAReplayOfAWaitingStartSendsNothing(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	id, operation := start.Source.ExecutionID, uuid.NewString()
	remote.partialPrepare = true
	if r, err := c.Move(t.Context(), id, operation, testRemote); err == nil || r.Phase != PhasePreparing {
		t.Fatalf("partial move: %s %v", r.Phase, err)
	}
	remote.partialPrepare = false
	calls := remote.prepareCalls
	wait := func(reason string) {
		for allocation, o := range remote.records {
			o.Waiting = reason
			remote.records[allocation] = o
		}
	}
	wait("no room")
	for range 3 {
		r, err := c.Move(t.Context(), id, operation, testRemote)
		pending, ok := errors.AsType[*StartPending](err)
		if r.Phase != PhasePreparing || !ok || pending.Reason != "no room" || remote.prepareCalls != calls {
			t.Fatalf("replay while it waits: %s %v after %d prepares", r.Phase, err, remote.prepareCalls-calls)
		}
	}
	wait("")
	if r, err := c.Move(t.Context(), id, operation, testRemote); err != nil || r.Phase != PhaseActive || remote.activated != 1 {
		t.Fatalf("replay once it runs: %s %v", r.Phase, err)
	}
}
