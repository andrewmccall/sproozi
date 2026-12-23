package home

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/google/uuid"
)

const testWaiting = "its node is starting the sandbox, which can include downloading its image"

// result is what a request that runs in the background came to.
type result struct {
	status Status
	err    error
}

// waitingMove moves a new session to a cluster whose sandbox does not start, and
// returns the move, which goes on. The test runs in a synctest bubble.
func waitingMove(t *testing.T) (s *Service, local, remote *placementFixture, id string, moved <-chan result) {
	t.Helper()
	s, local, remote, repo := testService(t)
	id = uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	reason := testWaiting
	remote.waits.Store(&reason)
	done := make(chan result, 1)
	go func() {
		status, err := s.Move(t.Context(), id, uuid.NewString(), testRemote)
		done <- result{status, err}
	}()
	synctest.Wait()
	return s, local, remote, id, done
}

func requireWaiting(t *testing.T, s *Service, id, reason string, moved <-chan result) {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-moved:
		t.Fatalf("the move ended while its sandbox could still start: %+v %v", r.status, r.err)
	default:
	}
	status, err := s.Status(id)
	if err != nil || status.Phase != string(session.PhasePreparing) || status.Waiting != reason || status.Problem != "" {
		t.Fatalf("a waiting session's status: phase %s, waiting %q, problem %q, %v", status.Phase, status.Waiting, status.Problem, err)
	}
}

// A session moved to a cluster whose sandbox takes long to start becomes active
// by itself, says meanwhile why it waits, and is prepared there once.
func TestAMovedSessionBecomesActiveHoweverLateItsSandboxRuns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, local, remote, id, moved := waitingMove(t)
		time.Sleep(10 * time.Minute)
		requireWaiting(t, s, id, testWaiting, moved)
		other := "no node can run its sandbox: 0/2 nodes are available"
		remote.waits.Store(&other)
		time.Sleep(time.Minute)
		requireWaiting(t, s, id, other, moved)
		if remote.attempts != 1 {
			t.Fatalf("the checkpoint was sent %d times while nothing could take it", remote.attempts)
		}
		remote.waits.Store(nil)
		r := <-moved
		if r.err != nil || r.status.Phase != string(session.PhaseActive) || r.status.Placement != testRemote {
			t.Fatalf("move once its sandbox ran: %+v %v", r.status, r.err)
		}
		if status, err := s.Status(id); err != nil || status.Phase != string(session.PhaseActive) || status.Waiting != "" {
			t.Fatalf("status once it is active: %+v %v", status, err)
		}
		if local.stops != 1 || len(remote.rows) != 1 || remote.prepares != 1 || remote.activations != 1 {
			t.Fatalf("one move made %d stops, %d visits, %d prepares and %d activations", local.stops, len(remote.rows),
				remote.prepares, remote.activations)
		}
	})
}

// While a moved session waits, another command on it is answered at once: cancel
// ends it and its move, and stop and rm say what to run instead.
func TestCommandsOnASessionThatWaitsAtAClusterAreAnsweredAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, _, remote, id, moved := waitingMove(t)
		time.Sleep(10 * time.Minute)
		began := time.Now()
		for _, action := range []string{ActionStop, ActionRemove} {
			q := Request{Action: action, ID: id}
			if action == ActionStop {
				q.OperationID = uuid.NewString()
			}
			if r := exchange(t, s, q); !r.Rejected || !strings.Contains(r.Error, "sproozi cancel "+id) {
				t.Fatalf("%s of a waiting session replied %+v", action, r)
			}
		}
		if status, err := s.Cancel(t.Context(), id, uuid.NewString()); err != nil || status.Phase != string(session.PhaseCancelled) {
			t.Fatalf("cancel of a waiting session: %s %v", status.Phase, err)
		}
		if took := time.Since(began); took > time.Second {
			t.Fatalf("the commands took %s", took)
		}
		if r := <-moved; r.err == nil {
			t.Fatalf("the cancelled session's move succeeded: %+v", r.status)
		}
		if remote.aborts != 1 || remote.activations != 0 {
			t.Fatalf("the cancelled start was aborted %d times and activated %d times", remote.aborts, remote.activations)
		}
		if status, err := s.Status(id); err != nil || status.Phase != string(session.PhaseCancelled) || status.Waiting != "" {
			t.Fatalf("status after the cancellation: %+v %v", status, err)
		}
	})
}

// A cluster that finds that the waiting session can never start ends the move
// with its reason and the work kept (ADR 0067).
func TestAWaitingMoveEndsOnceTheClusterRefusesIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, _, remote, id, moved := waitingMove(t)
		time.Sleep(10 * time.Minute)
		requireWaiting(t, s, id, testWaiting, moved)
		remote.refuse = &session.StartRefused{Reason: testRefusal}
		remote.waits.Store(nil)
		r := <-moved
		if !errors.Is(r.err, session.ErrStartEnded) || !strings.Contains(r.err.Error(), testRefusal) ||
			r.status.Phase != string(PhaseRetained) {
			t.Fatalf("move that can never start: %s %v", r.status.Phase, r.err)
		}
	})
}

// An executor that restarts while a moved session waits does not end the wait. One
// that stays away does, and recover then waits in the same way.
func TestAWaitingMoveOutlivesAShortOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, _, remote, id, moved := waitingMove(t)
		time.Sleep(3 * time.Minute)
		remote.down.Store(true)
		time.Sleep(time.Minute)
		requireWaiting(t, s, id, "the last attempt to continue it failed; it is tried again", moved)
		remote.down.Store(false)
		time.Sleep(time.Minute)
		requireWaiting(t, s, id, testWaiting, moved)
		remote.down.Store(true)
		if r := <-moved; r.err == nil || errors.Is(r.err, session.ErrStartPending) {
			t.Fatalf("move through a long outage: %+v %v", r.status, r.err)
		}
		if status, err := s.Status(id); err != nil || status.Phase != string(session.PhasePreparing) || status.Waiting != "" {
			t.Fatalf("status after a long outage: %+v %v", status, err)
		}
		remote.down.Store(false)
		recovered := make(chan result, 1)
		go func() {
			status, err := s.Recover(t.Context(), id)
			recovered <- result{status, err}
		}()
		time.Sleep(10 * time.Minute)
		requireWaiting(t, s, id, testWaiting, recovered)
		remote.waits.Store(nil)
		if r := <-recovered; r.err != nil || r.status.Phase != string(session.PhaseActive) {
			t.Fatalf("recover once the sandbox ran: %+v %v", r.status, r.err)
		}
	})
}
