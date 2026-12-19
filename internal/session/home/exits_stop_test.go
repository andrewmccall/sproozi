package home

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
)

// An exited agent whose stop keeps failing binds at most one stop operation
// to its session however many sweeps see it, so the session's own stop and
// cancel are never refused for a full operation list.
func TestAnExitedAgentWhoseStopFailsBindsOneStop(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := startedOn(t, s, repo, testLocal)
	before, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	local.exited = &session.Exit{Code: 2}
	local.stopErr = errors.New("capture failed")
	for range 5 {
		select {
		case <-s.sweepExits(t.Context()):
		case <-time.After(5 * time.Second):
			t.Fatal("sweep did not finish")
		}
	}
	after, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	if added := len(after.Operations) - len(before.Operations); added > 1 {
		t.Fatalf("five sweeps bound %d stop operations", added)
	}
	execution, err := s.coordinator.Inspect(id)
	if err != nil || execution.Phase == session.PhaseActive {
		t.Fatalf("the failed stop left the execution %s: %v", execution.Phase, err)
	}
}

// A save that failed at the deadline is repeated by every sweep while what it
// needs is held, and by one sweep after that.
func TestAFailedSaveAtTheDeadlineIsRepeated(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		after time.Duration
		// seen: a sweep sees the stop due at the deadline, so the hold is over
		// when after has passed. Otherwise the computer slept until then.
		seen  bool
		fails int
		saved bool
	}{
		"before the deadline":      {-time.Minute, false, 0, false},
		"within the hold":          {time.Minute, false, 3, true},
		"after sleeping past it":   {8 * time.Hour, false, 3, true},
		"once after the hold":      {time.Hour, true, 0, true},
		"not twice after the hold": {time.Hour, true, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s, local, _, repo := testService(t)
				id := startedOn(t, s, repo, testLocal)
				local.exited, local.stopErr = &session.Exit{Code: -1, Deadline: true}, errors.New("capture failed")
				<-s.sweepExits(t.Context())
				status, err := s.Status(id)
				if err != nil || status.Phase != string(session.PhaseUnknownStop) {
					t.Fatalf("after the failed save: %s %v", status.Phase, err)
				}
				if test.seen {
					time.Sleep(time.Until(status.Deadline))
					<-s.sweepExits(t.Context())
				}
				time.Sleep(time.Until(status.Deadline) + test.after)
				for range test.fails {
					<-s.sweepExits(t.Context())
				}
				local.stopErr = nil
				<-s.sweepExits(t.Context())
				if status, err = s.Status(id); err != nil || (status.Phase == string(session.PhaseUnknownStop)) == test.saved {
					t.Fatalf("phase %s, want saved %v: %v", status.Phase, test.saved, err)
				}
			})
		})
	}
}
