package home

import (
	"context"
	"errors"
	"fmt"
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

const (
	// noConversationThere is why a move with no conversation doesn't start.
	noConversationThere = "it has no saved conversation, which a move to a cluster needs"
	// fromLastSave ends the reply where what the stop kept isn't known.
	fromLastSave = `, so it is stopped; continue it on this machine from its last save with "sproozi resume ID"`
	// lostAll and lostConversation end it with what the stop recorded as lost,
	// in the words of stop and status.
	lostAll = `, so it is stopped. It lost its work since the last save, which could not be saved. ` +
		`Continue it on this machine with "sproozi resume ID"`
	lostConversation = `, so it is stopped. It lost its conversation since the last save: it could not be found, read ` +
		`or saved. Its files are saved. Continue it on this machine with "sproozi resume ID"`
	workKept = `, so it is stopped with its work kept; continue it on this machine with "sproozi resume ID"`
)

// wantEnded fails unless r says that session id did not start for reason, and
// exactly end of what its stop left.
func wantEnded(t *testing.T, r Response, id, reason, end string) {
	t.Helper()
	want := "session " + id + " did not start at its destination: " + reason + strings.ReplaceAll(end, "ID", id)
	if !r.Rejected || r.Error != want {
		t.Fatalf("the reply is\n%q, want\n%q", r.Error, want)
	}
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
	wantEnded(t, r, id, noConversationThere, fromLastSave)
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
				wantEnded(t, exchange(t, s, Request{Action: ActionRecover, ID: id}), id, noConversationThere, fromLastSave)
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

// A move that ends without its destination says what its stop recorded as
// lost, in the words of stop and status, and claims that the work was kept only
// when a conversation was saved and nothing was lost.
func TestAnEndedMoveSaysWhatItsStopLost(t *testing.T) {
	t.Parallel()
	lose := func(lost session.Lost) func(*session.Stopped) {
		return func(stopped *session.Stopped) {
			stopped.ThreadID, stopped.Checkpoint, stopped.CheckpointDigest = stopped.Launch.ThreadID, nil, ""
			stopped.Exit = (*session.Exit)(nil).CouldNotSave()
			stopped.Exit.Lost = lost
			if lost == session.LostConversation {
				stopped.Workspace = []byte("files")
			}
		}
	}
	for name, c := range map[string]struct {
		turnless bool
		ended    func(*session.Stopped)
		reason   string
		end      string
	}{
		"no conversation":                  {turnless: true, reason: noConversationThere, end: fromLastSave},
		"no conversation, files lost":      {ended: lose(session.LostAll), reason: noConversationThere, end: lostAll},
		"conversation lost, files saved":   {ended: lose(session.LostConversation), reason: noConversationThere, end: lostConversation},
		"conversation saved, then refused": {reason: testRefusal, end: workKept},
	} {
		for _, action := range []string{ActionMove, ActionRecover} {
			t.Run(name+"/"+action, func(t *testing.T) {
				t.Parallel()
				s, local, remote, repo := testService(t)
				local.turnless, local.ended = c.turnless, c.ended
				remote.refuse = &session.StartRefused{Reason: c.reason}
				id := uuid.NewString()
				startSetup(t, s, id, uuid.NewString(), repo)
				remote.down.Store(action == ActionRecover)
				r := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
				if action == ActionRecover {
					if r.Rejected || r.Error == "" {
						t.Fatalf("a move to a destination that can't be reached replied %+v", r)
					}
					remote.down.Store(false)
					r = exchange(t, s, Request{Action: ActionRecover, ID: id})
				}
				wantEnded(t, r, id, c.reason, c.end)
				status, err := s.Status(id)
				if err != nil || (status.Exit == nil) != (c.ended == nil) {
					t.Fatalf("status: %+v %v", status, err)
				}
			})
		}
	}
}

// What the stop lost is still said when the refused destination had already
// prepared a visit, which is retired after that stop, also while that visit is
// not proven gone and when the deadline ends the move.
func TestAnEndedMoveSaysTheLossOfItsOwnStop(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			t.Parallel()
			endedMoveSaysItsLoss(t, late)
		})
	}
}

func endedMoveSaysItsLoss(t *testing.T, late bool) {
	s, local, remote, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Resume(t.Context(), id, uuid.NewString(), nil)
	if err != nil {
		t.Fatal(err)
	}
	local.ended = func(stopped *session.Stopped) {
		stopped.Checkpoint, stopped.CheckpointDigest = nil, ""
		stopped.Exit = (*session.Exit)(nil).CouldNotSave()
	}
	remote.lostPrepare = true
	moved := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
	if moved.Error == "" || moved.Rejected {
		t.Fatalf("a move whose prepare reply was lost replied %+v", moved)
	}
	remote.refuseActivate = &session.StartRefused{Reason: testRefusal}
	if late {
		passDeadline(t, s, resumed.ExecutionID)
	}
	remote.unreachableAbort = true
	r := exchange(t, s, Request{Action: ActionRecover, ID: id})
	if !r.Rejected || !strings.Contains(r.Error, "has not shown that nothing runs") || strings.Contains(r.Error, "work kept") {
		t.Fatalf("recover while the visit is not proven gone replied %+v", r)
	}
	remote.unreachableAbort = false
	r = exchange(t, s, Request{Action: ActionRecover, ID: id})
	if !late {
		wantEnded(t, r, id, testRefusal, lostAll)
		return
	}
	want := "session " + id + " reached its deadline before it started" + strings.ReplaceAll(lostAll, "ID", id) +
		", which gives it a new deadline"
	if !r.Rejected || r.Error != want {
		t.Fatalf("the reply is\n%q, want\n%q", r.Error, want)
	}
}

// Every refusal of a move names the session the person typed, also once a
// resume continued it in another execution.
func TestAMoveRefusalNamesTheSession(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	local.turnless = true
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Resume(t.Context(), id, uuid.NewString(), []string{"--search"})
	if err != nil || resumed.ExecutionID == id {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	move := func() Response {
		return exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
	}
	if r := move(); !r.Rejected || !strings.HasPrefix(r.Error, "home: "+id+" was started with harness arguments") {
		t.Fatalf("a move with harness arguments replied %+v", r)
	}
	if _, err = s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	local.unstarted = true
	if r := move(); !r.Rejected || !strings.HasPrefix(r.Error, "home: "+id+" has no conversation to move yet") {
		t.Fatalf("a move before the first turn replied %+v", r)
	}
}
