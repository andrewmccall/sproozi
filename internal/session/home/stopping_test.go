package home

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
)

// A stop that waits is shown with its reason and the command that finishes it,
// also to a command that comes later. A move's own stop is finished by recover.
func TestAnUnfinishedStopIsShownWithItsReason(t *testing.T) {
	t.Parallel()
	const reason = "the current Codex turn to complete"
	for action, next := range map[string]string{ActionStop: "sproozi stop ", ActionMove: "sproozi recover "} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s, local, id := started(t, clockAhead)
			local.stopErr = &harness.NativeTurnPending{Waiting: reason}
			if r := exchange(t, s, commandFor(s, id, action)); r.Error == "" {
				t.Fatalf("%s finished: %+v", action, r)
			}
			status, err := s.Status(id)
			if err != nil || status.Waiting != reason || status.Next != next+id {
				t.Errorf("status: waiting %q, next %q, %v", status.Waiting, status.Next, err)
			}
			listed, err := s.Sessions(work.SessionQuery{})
			if err != nil || len(listed) != 1 || listed[0].Waiting != reason || listed[0].Next != next+id {
				t.Errorf("listed: %+v %v", listed, err)
			}
			local.stopErr = nil
			if r := exchange(t, s, command(ActionRecover, id)); r.Error != "" {
				t.Fatalf("recover: %s", r.Error)
			}
			if status, err = s.Status(id); err != nil || status.Waiting != "" || status.Next == next+id {
				t.Errorf("afterwards: waiting %q, next %q, %v", status.Waiting, status.Next, err)
			}
		})
	}
}

// While a first attempt runs, there is no reason to show.
func TestAStopInProgressShowsNoReason(t *testing.T) {
	t.Parallel()
	s, local, id := started(t, clockAhead)
	entered, _ := holdStop(local)
	ctx, release := context.WithCancel(t.Context())
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := s.Stop(ctx, id, uuid.NewString())
		done <- err
	}()
	awaitHomeSignal(t, entered)
	status, err := s.Status(id)
	if err != nil || status.Phase != string(session.PhaseStopping) || status.Waiting != "" ||
		status.Next != "sproozi stop "+id {
		t.Errorf("status: %s, waiting %q, next %q, %v", status.Phase, status.Waiting, status.Next, err)
	}
	release()
	awaitHomeResult(t, done, true)
}
