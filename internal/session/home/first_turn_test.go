package home

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
)

// countRequests counts every request that reaches the executor.
func (e *wireExecutor) countRequests() *atomic.Int32 {
	var requests atomic.Int32
	count := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		requests.Add(1)
		next.ServeHTTP(w, r)
	}
	e.answer.Store(&count)
	return &requests
}

// A move before the first finished turn is refused while the agent still runs:
// nothing is stopped or recorded, and the reply says to finish a turn. Once one
// has, the same move goes through.
func TestAMoveBeforeTheFirstTurnLeavesTheAgentRunning(t *testing.T) {
	t.Parallel()
	s, local, _, repo, executor := unlimitedWire(t)
	local.unstarted = true
	requests := executor.countRequests()
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	before, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	move := Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote}
	r := exchange(t, s, move)
	want := "home: " + id + " has no conversation to move yet, so it was not stopped and runs on here; " +
		"finish a turn in it, then move it to " + testRemote
	if !r.Rejected || r.Error != want {
		t.Fatalf("a move before the first turn replied %+v", r)
	}
	after, err := s.readCatalog(id)
	if err != nil || len(after.Operations) != len(before.Operations) ||
		!reflect.DeepEqual(after.Current, before.Current) || local.stops != 0 || requests.Load() != 0 {
		t.Fatalf("the refused move changed the session: %+v %v, %d stops, %d requests", after, err, local.stops,
			requests.Load())
	}
	if st, err := s.Status(id); err != nil || st.Phase != string(session.PhaseActive) {
		t.Fatalf("status after the refused move: %+v %v", st, err)
	}
	local.unstarted = false
	if r = exchange(t, s, move); r.Error != "" || r.Status == nil || r.Status.Phase != string(session.PhaseActive) {
		t.Fatalf("the move once a turn finished replied %+v", r)
	}
}

// A stop can keep no conversation although the check before it did not
// say so, as when a supervisor of an earlier release does not. The move then ends with the
// session stopped on this machine, its files kept, and nothing was asked of
// the cluster.
func TestAMoveWhoseStopKeepsNoConversationStopsTheSessionWithItsFiles(t *testing.T) {
	t.Parallel()
	s, local, remote, repo, executor := unlimitedWire(t)
	local.turnless, local.unstartedErr = true, errors.New("no answer")
	requests := executor.countRequests()
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	r := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
	wantRefusedProblem(t, r, id, "it has no saved conversation, which a move to a cluster needs")
	if requests.Load() != 0 || local.stops != 1 || remote.attempts != 0 {
		t.Fatalf("%d requests, %d local stops, %d preparations", requests.Load(), local.stops, remote.attempts)
	}
	wantStoppedAndResumable(t, s, id, "", "")
}

// earlierClient answers a launch without a conversation as every release up
// to v0.3.2 did: it refused the launch itself, whatever it was asked.
type earlierClient struct{ *profile.Client }

var errInvalidLaunch = errors.New("profile: invalid launch")

func (earlierClient) Inspect(context.Context, session.Launch) (session.Observation, error) {
	return session.Observation{}, errInvalidLaunch
}
func (earlierClient) AbortPreparation(context.Context, session.Launch) error { return errInvalidLaunch }

// A session an earlier release stranded by such a move gets out: recover ends
// the move with the session stopped and its files kept, a new move says to
// recover first, and cancel, also one the earlier release began, finishes.
func TestASessionStrandedBeforeItsFirstTurnGetsOut(t *testing.T) {
	t.Parallel()
	for _, way := range []string{ActionRecover, ActionCancel, "earlier cancel"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			s, local, _, repo, executor := unlimitedWire(t)
			local.turnless = true
			requests := executor.countRequests()
			id := uuid.NewString()
			reopen := func(cluster session.Placement) {
				t.Helper()
				if err := s.coordinator.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				s.coordinator, err = session.Open(filepath.Join(s.config.Directory, "journal"),
					map[string]session.Placement{testLocal: local, testRemote: cluster}, testLimit)
				if err != nil {
					t.Fatal(err)
				}
			}
			client := s.placements[testRemote].(*profile.Client)
			reopen(earlierClient{client})
			startSetup(t, s, id, uuid.NewString(), repo)
			moved := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
			if !strings.Contains(moved.Error, errInvalidLaunch.Error()) {
				t.Fatalf("the earlier release's move replied %+v", moved)
			}
			cancelling := uuid.NewString()
			if way == "earlier cancel" {
				if r := exchange(t, s, Request{Action: ActionCancel, ID: id, OperationID: cancelling}); r.Error == "" {
					t.Fatalf("the earlier release's cancel replied %+v", r)
				}
			}
			reopen(client)
			switch way {
			case ActionRecover:
				again := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
				if !again.Rejected || !strings.Contains(again.Error, "sproozi recover "+id) {
					t.Fatalf("a move of the stranded session replied %+v", again)
				}
				wantRefusedProblem(t, exchange(t, s, Request{Action: ActionRecover, ID: id}), id, "it has no saved conversation")
				wantStoppedAndResumable(t, s, id, "", "")
			default:
				q := Request{Action: ActionCancel, ID: id, OperationID: cancelling}
				if way != ActionCancel {
					q = Request{Action: ActionRecover, ID: id}
				}
				if r := exchange(t, s, q); r.Error != "" || r.Status == nil || r.Status.Phase != string(session.PhaseCancelled) {
					t.Fatalf("%s of the stranded session replied %+v", q.Action, r)
				}
				if r := exchange(t, s, Request{Action: ActionRemove, ID: id}); r.Error != "" {
					t.Fatalf("rm of the cancelled session replied %+v", r)
				}
			}
			if requests.Load() != 0 {
				t.Fatalf("%d requests reached the cluster", requests.Load())
			}
		})
	}
}
