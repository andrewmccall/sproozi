package session

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/google/uuid"
)

const testMaxCheckpoint = int64(8 << 20)
const testThread = "01a126e8-288d-7350-9b52-627e16048343"
const testCapability = "model.inference"
const testLocal = "local"
const testRemote = "remote"
const testIgnoredFile = "needed.bin"

func TestCancelUnknownActivationWithExactKnownIncarnation(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	remote.lostActivate = true
	r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err == nil || r.Phase != PhaseActivating {
		t.Fatalf("expected retained activation intent: %+v %v", r, err)
	}
	op := r.Operations[len(r.Operations)-1]
	o := remote.records[op.Launch.AllocationID]
	o.State = PlacementUnknown
	remote.records[op.Launch.AllocationID] = o
	r, err = c.Cancel(context.Background(), r.ID, uuid.NewString(), nil)
	if err != nil {
		t.Fatalf("cancel unknown exact incarnation: %v", err)
	}
	if remote.aborted != 1 {
		t.Errorf("aborts = %d, want 1 on the exact known incarnation", remote.aborted)
	}
	if r.Phase != PhaseUnknownUsage || r.CancelOperation == "" {
		t.Errorf("phase = %s, cancellation = %q; want retained cancellation with unknown usage", r.Phase, r.CancelOperation)
	}
	if r.Active == nil || !r.Active.ActualStopped {
		t.Fatalf("active = %+v, want the aborted incarnation retained as a fenced writer", r.Active)
	}
	if got := r.Remaining[testCapability].Units.Value; got != afterSeedUnits {
		t.Errorf("remaining units = %d, want %d: cancellation refunded unknown usage", got, afterSeedUnits)
	}
	if r.Checkpoint.Metadata.SHA256 != start.Stopped.CheckpointDigest {
		t.Error("cancellation replaced the committed checkpoint")
	}
}

// The coordinator distinguishes the Placement.Stop outcomes: a fenced writer
// with unsealed usage is unknown usage, any other failure is an unknown stop.
// Neither releases the allocation or prepares the destination.
func TestStopOutcomeSeparatesUnsealedUsageFromUnknownStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		unsealed   bool
		saveFails  bool
		wantPhase  Phase
		wantFenced bool
	}{
		{name: "fenced writer, unsealed usage", unsealed: true, wantPhase: PhaseUnknownUsage, wantFenced: true},
		{name: "unreachable placement", wantPhase: PhaseUnknownStop},
		// A failed save leaves nothing unknown: the stop is repeated.
		{name: "fenced writer, failed save", saveFails: true, wantPhase: PhaseStopping},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, local, remote, start := setup(t)
			r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote)
			if err != nil {
				t.Fatal(err)
			}
			remote.unsealed, remote.saveFails, remote.unknownStop = tc.unsealed, tc.saveFails, !tc.unsealed && !tc.saveFails
			r, err = c.Move(t.Context(), r.ID, uuid.NewString(), testLocal)
			if err == nil {
				t.Fatal("move succeeded without sealed source usage")
			}
			if r.Phase != tc.wantPhase {
				t.Errorf("phase = %s, want %s", r.Phase, tc.wantPhase)
			}
			if r.Active == nil || r.Active.ActualStopped != tc.wantFenced {
				t.Errorf("active visit = %+v, want fenced=%v", r.Active, tc.wantFenced)
			}
			if local.prepareCalls != 0 {
				t.Errorf("destination prepared %d times before the source was accounted", local.prepareCalls)
			}
		})
	}
}

// A new execution starts from a Git workspace with no native thread. The
// coordinator drives its first visit like any other, keeps the launch
// unchanged, and binds the genuine thread reported by the first stop.
func TestFirstVisitFromWorkspaceBindsGenuineThreadAtFirstStop(t *testing.T) {
	t.Parallel()
	c, _, local, remote, start := setup(t)
	first := start.Source
	first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	first.ThreadID, first.CheckpointDigest = "", ""
	files := []byte("captured git workspace")
	r, err := c.Create(first, files, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhasePreparing || r.ThreadID != "" || r.Workspace == "" || r.Checkpoint != (Checkpoint{}) {
		t.Fatalf("new execution = %+v, want a preparing first visit without thread or checkpoint", r)
	}
	if _, err = c.Create(first, []byte("different workspace"), ""); err == nil {
		t.Fatal("retry replaced the retained workspace input")
	}
	if r, err = c.Recover(t.Context(), first.ExecutionID); err != nil || r.Phase != PhaseActive {
		t.Fatalf("first visit did not activate: %+v %v", r, err)
	}
	if local.activated != 1 {
		t.Fatalf("local activations = %d, want 1", local.activated)
	}
	r, err = c.Move(t.Context(), first.ExecutionID, uuid.NewString(), testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if r.ThreadID != testThread {
		t.Errorf("execution thread = %q, want the stopped visit's %q", r.ThreadID, testThread)
	}
	if !SameLaunch(r.Visits[0].Launch, first) || r.Visits[0].Launch.ThreadID != "" {
		t.Errorf("first visit launch changed after binding: %+v", r.Visits[0].Launch)
	}
	if r.Active.Launch.ThreadID != testThread || remote.activated != 1 {
		t.Errorf("destination launch = %+v, want the bound thread", r.Active.Launch)
	}
}

// A person who moved to another conversation, as with /clear, is kept there:
// the stop's thread and checkpoint become the execution's, the sealed visits
// keep their own launches, and the next visit resumes the new conversation. A
// checkpoint of another thread than the stop names changes nothing.
func TestStopMovesTheExecutionToTheConversationItKept(t *testing.T) {
	t.Parallel()
	const moved = "87654321-4321-4321-4321-cba987654321"
	c, _, local, remote, start := setup(t)
	id := start.Source.ExecutionID
	if _, err := c.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
		t.Fatal(err)
	}
	remote.moved = moved
	remote.data, remote.digest = buildArtifact(t, moved)
	local.data, local.digest = remote.data, remote.digest
	r, err := c.Move(t.Context(), id, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	last := r.Visits[len(r.Visits)-1]
	if r.ThreadID != moved || r.Active.Launch.ThreadID != moved || last.Launch.ThreadID != testThread {
		t.Fatalf("execution %s, next visit %s, last visit %s", r.ThreadID, r.Active.Launch.ThreadID, last.Launch.ThreadID)
	}
	if err = validateRecord(r); err != nil {
		t.Fatalf("the moved execution's record is refused: %v", err)
	}
	local.moved = "11111111-2222-4333-8444-555555555555"
	if _, err = c.Finalize(t.Context(), id, uuid.NewString()); err == nil {
		t.Fatal("a checkpoint of another conversation than the stop names was kept")
	}
	if r, err = c.Inspect(id); err != nil || r.ThreadID != moved {
		t.Fatalf("the refused checkpoint changed the execution's conversation to %s, %v", r.ThreadID, err)
	}
}

// A visit with no native conversation stops without a checkpoint; the
// execution keeps its retained workspace, and the next visit starts again from
// it with the same harness arguments until a later stop binds the thread.
// workLogin is a named login a session keeps.
const workLogin = "work"

func TestTurnlessStopKeepsWorkspaceAndRestartsFromIt(t *testing.T) {
	t.Parallel()
	c, dir, local, remote, start := setup(t)
	first := start.Source
	first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	first.ThreadID, first.CheckpointDigest = "", ""
	first.HarnessArgs = []string{"--search"}
	first.Login = workLogin
	if _, err := c.Create(first, []byte("captured git workspace"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Recover(t.Context(), first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	local.turnless = true
	r, err := c.Finalize(t.Context(), first.ExecutionID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseIdle || r.Active != nil || r.ThreadID != "" || r.hasCheckpoint() || len(r.Visits) != 1 ||
		r.Visits[0].CheckpointDigest != "" || r.Workspace == "" {
		t.Fatalf("turnless stop = %+v", r)
	}
	if r.Remaining[testCapability].Units.Value != r.Ceiling[testCapability].Units.Value-visitUnits {
		t.Fatalf("turnless visit usage not charged: %+v", r.Remaining)
	}
	r, err = c.Move(t.Context(), first.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseActive || r.Active.Launch.ThreadID != "" || r.Active.Launch.CheckpointDigest != "" ||
		r.Active.Launch.Epoch != 2 || !slices.Equal(r.Active.Launch.HarnessArgs, first.HarnessArgs) ||
		r.Active.Launch.Login != workLogin {
		t.Fatalf("restart from workspace = %+v", r.Active)
	}
	local.turnless = false
	if r, err = c.Move(t.Context(), first.ExecutionID, uuid.NewString(), testRemote); err != nil {
		t.Fatal(err)
	}
	if r.ThreadID != testThread || !r.hasCheckpoint() || remote.activated != 1 {
		t.Fatalf("later stop did not bind the conversation: %+v", r)
	}
	// A move keeps the session's named login at the destination (ADR 0049).
	if r.Active == nil || r.Active.Launch.Login != workLogin {
		t.Fatalf("the move lost the session's login: %+v", r.Active)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if _, err = reopened.Inspect(first.ExecutionID); err != nil {
		t.Fatalf("journal with a turnless visit did not reload: %v", err)
	}
	// A visit from the retained workspace cannot follow a kept checkpoint.
	r, err = reopened.Inspect(first.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	stale := r
	stale.Active = &Visit{Launch: r.Visits[0].Launch, Incarnation: r.Active.Incarnation}
	stale.Active.Launch.AllocationID, stale.Active.Launch.Epoch = uuid.NewString(), r.Epoch
	stale.Active.Launch.Allowances = cloneAllowances(r.Remaining)
	if validateRecord(stale) == nil {
		t.Fatal("workspace visit accepted after a kept checkpoint")
	}
}

// A first visit stopped at its deadline without a conversation restarts from
// the files it left, not from those it started with.
func TestAVisitWithoutAConversationRestartsFromTheFilesItLeft(t *testing.T) {
	t.Parallel()
	c, _, local, _, start := setup(t)
	first := start.Source
	first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	first.ThreadID, first.CheckpointDigest = "", ""
	r, err := c.Create(first, []byte("captured git workspace"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Recover(t.Context(), first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	// The checkpoint of a sandbox whose agent had no conversation.
	root := filepath.Join(testutil.PrivateDir(t), "session")
	repo, err := savedsession.Restore(t.Context(), local.data, root, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	data, meta, err := savedsession.Capture(t.Context(), harness.NativeCodex, "", repo, "", nil, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	local.turnless, local.files, local.filesDigest = true, data, meta.SHA256
	if r, err = c.Finalize(t.Context(), first.ExecutionID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseIdle || !r.hasCheckpoint() || r.ThreadID != "" {
		t.Fatalf("stop = %+v", r)
	}
	if r, err = c.Move(t.Context(), first.ExecutionID, uuid.NewString(), testLocal); err != nil || r.Phase != PhaseActive {
		t.Fatalf("restart = %+v %v", r, err)
	}
	if got := local.restored; !bytes.Equal(got, local.files) || r.Active.Launch.ThreadID != "" ||
		r.Active.Launch.CheckpointDigest != meta.SHA256 {
		t.Fatalf("restarted from %d bytes as %+v", len(got), r.Active.Launch)
	}
	// Its next stop binds the conversation that the person began there.
	local.turnless = false
	if r, err = c.Finalize(t.Context(), first.ExecutionID, uuid.NewString()); err != nil || r.ThreadID != testThread {
		t.Fatalf("stop with a conversation = %+v %v", r, err)
	}
}

// A stop that gave up waiting for the native turn stays pending with the
// writer running; repeating it finishes once the turn completes.
func TestStopWaitingForTurnStaysStopping(t *testing.T) {
	t.Parallel()
	c, _, local, _, start := setup(t)
	first := start.Source
	first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	first.ThreadID, first.CheckpointDigest = "", ""
	if _, err := c.Create(first, []byte("captured git workspace"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Recover(t.Context(), first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	start.Source = first
	local.pendingTurn = true
	op := uuid.NewString()
	r, err := c.Finalize(t.Context(), start.Source.ExecutionID, op)
	if !errors.Is(err, harness.ErrNativeTurnPending) || r.Phase != PhaseStopping || r.Active == nil {
		t.Fatalf("pending stop: %+v %v", r.Phase, err)
	}
	if r, err = c.Inspect(start.Source.ExecutionID); err != nil || r.Phase != PhaseStopping {
		t.Fatalf("retained pending stop: %+v %v", r.Phase, err)
	}
	if waiting := c.Waiting(r.ID); waiting != "the current turn" {
		t.Fatalf("the stop waits for %q", waiting)
	}
	// Another stop request, with its own operation, continues the same stop.
	if _, err = c.Finalize(t.Context(), start.Source.ExecutionID, uuid.NewString()); !errors.Is(err, harness.ErrNativeTurnPending) {
		t.Fatalf("second stop did not continue the pending one: %v", err)
	}
	local.pendingTurn = false
	if r, err = c.Finalize(t.Context(), start.Source.ExecutionID, uuid.NewString()); err != nil || r.Phase != PhaseIdle {
		t.Fatalf("repeated stop: %+v %v", r.Phase, err)
	}
	if waiting := c.Waiting(r.ID); waiting != "" {
		t.Fatalf("the finished stop waits for %q", waiting)
	}
	if r.Operations[len(r.Operations)-1].ID != op {
		t.Fatal("repeated stop added an operation instead of finishing the pending one")
	}
}

// A stop or move that would wait for the person, whose input it pauses, is
// refused before anything is recorded: the same operation stops the session
// later. A placement that can't say doesn't hold the stop.
func TestAnOpenDialogRefusesAStopBeforeItBegins(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	id, op := start.Source.ExecutionID, uuid.NewString()
	before, err := c.Move(t.Context(), id, uuid.NewString(), testRemote)
	if err != nil || before.Phase != PhaseActive {
		t.Fatalf("active execution: %+v %v", before.Phase, err)
	}
	remote.dialog = "an open dialog to be closed"
	_, stopErr := c.Finalize(t.Context(), id, op)
	_, moveErr := c.Move(t.Context(), id, uuid.NewString(), testLocal)
	for _, err := range []error{stopErr, moveErr} {
		if !errors.Is(err, harness.ErrNativeDialogOpen) || !strings.Contains(err.Error(), remote.dialog) {
			t.Fatalf("stop with an open dialog: %v", err)
		}
	}
	if after, err := c.Inspect(id); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("the refused stop changed the session: %+v %v", after, err)
	}
	// An earlier release's image after /clear: nothing goes on, --anyway included.
	remote.dialog, remote.dialogErr = "", harness.ErrOlderImageChat
	for _, stop := range []func(context.Context, string, string) (Record, error){c.Finalize, c.FinalizeWhole} {
		if _, err := stop(t.Context(), id, op); !errors.Is(err, harness.ErrOlderImageChat) {
			t.Fatalf("stop of an earlier image after /clear: %v", err)
		}
	}
	remote.dialogErr = errors.New("no answer")
	if r, err := c.Finalize(t.Context(), id, op); err != nil || r.Phase != PhaseIdle {
		t.Fatalf("stop of a session that can't say: %+v %v", r.Phase, err)
	}
}

// A person's stop that would leave out part of the workspace is refused before anything
// is recorded, unless they take it or it can't be told. Every other end goes on.
func TestAStopThatWouldLeaveSomethingOutIsRefusedBeforeItBegins(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*Coordinator, *fakePlacement, context.Context, string, string) (Record, error){
		"repaired": func(c *Coordinator, p *fakePlacement, ctx context.Context, id, op string) (Record, error) {
			p.leavesOut = nil
			return c.FinalizeWhole(ctx, id, op)
		},
		"can't be told": func(c *Coordinator, p *fakePlacement, ctx context.Context, id, op string) (Record, error) {
			p.dialogErr = errors.New("no answer")
			return c.FinalizeWhole(ctx, id, op)
		},
		"anyway": func(c *Coordinator, _ *fakePlacement, ctx context.Context, id, op string) (Record, error) {
			return c.Finalize(ctx, id, op)
		},
		"moved anyway": func(c *Coordinator, _ *fakePlacement, ctx context.Context, id, op string) (Record, error) {
			return c.Move(ctx, id, op, testLocal)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _, _, remote, start := setup(t)
			id, op := start.Source.ExecutionID, uuid.NewString()
			before, err := c.Move(t.Context(), id, uuid.NewString(), testRemote)
			if err != nil || before.Phase != PhaseActive {
				t.Fatalf("active execution: %+v %v", before.Phase, err)
			}
			remote.leavesOut = &workspace.Omissions{Count: 12, Listed: []workspace.Omission{{Path: ".git", Reason: "an unfinished merge"}}}
			_, err = c.FinalizeWhole(t.Context(), id, op)
			if left, ok := errors.AsType[*LeavesOut](err); !ok || left.Omitted.Count != 12 || !errors.Is(err, harness.ErrNativeDialogOpen) ||
				!strings.Contains(err.Error(), `".git": an unfinished merge`) || !strings.Contains(err.Error(), "and 11 more") {
				t.Fatalf("stop that would leave something out: %v", err)
			}
			if _, moveErr := c.MoveWhole(t.Context(), id, op, testLocal); moveErr == nil || moveErr.Error() != err.Error() {
				t.Fatalf("move that would leave something out: %v", moveErr)
			}
			if after, err := c.Inspect(id); err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("the refused stop changed the session: %+v %v", after, err)
			}
			want := PhaseIdle
			if name == "moved anyway" {
				want = PhaseActive
			}
			if r, err := end(c, remote, t.Context(), id, op); err != nil || r.Phase != want {
				t.Fatalf("stop: %+v %v", r.Phase, err)
			}
		})
	}
}

// A service that shuts down while it asks about a dialog records no stop: the
// session runs on, and the next stop asks again.
func TestAStopEndedWhileItAsksAboutADialogRecordsNothing(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	id := start.Source.ExecutionID
	before, err := c.Move(t.Context(), id, uuid.NewString(), testRemote)
	if err != nil || before.Phase != PhaseActive {
		t.Fatalf("active execution: %+v %v", before.Phase, err)
	}
	for name, stop := range map[string]func(context.Context) (Record, error){
		"a stop": func(ctx context.Context) (Record, error) { return c.Finalize(ctx, id, uuid.NewString()) },
		"a move": func(ctx context.Context) (Record, error) { return c.Move(ctx, id, uuid.NewString(), testLocal) },
	} {
		ctx, shutDown := context.WithCancel(t.Context())
		remote.asked = shutDown
		if _, err := stop(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s as the service shut down: %v", name, err)
		}
		if after, err := c.Inspect(id); err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("%s that ended changed the session: %s %v", name, after.Phase, err)
		}
	}
}

// A deadline never asks: the agent has ended by then, and nothing may hold the
// save of its work.
func TestAnOpenDialogNeverHoldsAStopPastTheDeadline(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err != nil || r.Phase != PhaseActive {
		t.Fatalf("active execution: %+v %v", r.Phase, err)
	}
	remote.dialog = "an open dialog to be closed"
	remote.asked = func() { t.Error("asked about a dialog past the deadline") }
	c.now = func() time.Time { return r.Deadline }
	if r, err = c.Finalize(t.Context(), r.ID, uuid.NewString()); err != nil || r.Phase != PhaseIdle {
		t.Fatalf("stop past the deadline: %+v %v", r.Phase, err)
	}
}

func TestAnOpenDialogNeverRefusesACancel(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	if r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote); err != nil || r.Phase != PhaseActive {
		t.Fatalf("active execution: %+v %v", r.Phase, err)
	}
	remote.dialog = "an open dialog to be closed"
	if _, err := c.Cancel(t.Context(), start.Source.ExecutionID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
}

type fakePlacement struct {
	// cannotStop is what CannotStop reports; stopRefused makes Stop report it instead.
	cannotStop  error
	stopRefused bool
	// dialog is what OpenDialog reports, unless dialogErr fails it.
	dialog    string
	dialogErr error
	// leavesOut is what LeavesOut reports, which fails as dialogErr does.
	leavesOut *workspace.Omissions
	// asked, when set, runs when OpenDialog is asked.
	asked  func()
	data   []byte
	digest string
	// moved is the thread a stop reports instead of the launch's.
	moved                                 string
	records                               map[string]Observation
	prepared, activated, stopped, aborted int
	lostPrepare, lostActivate, lostStop   bool
	partialPrepare                        bool
	// failActivate refuses activation, leaving the incarnation prepared.
	failActivate bool
	// inspectErr fails Inspect, as Docker does once a prepared supervisor
	// stopped itself at its deadline.
	inspectErr error
	// inspections counts Inspect calls.
	prepareCalls, inspections int
	unknownStop               bool
	// saveFails proves the writer stopped and its usage sealed, but its save failed.
	saveFails    bool
	missingUsage bool
	unsealed     bool
	// turnless stops a visit from the retained workspace with no native
	// conversation: no thread and no checkpoint.
	turnless bool
	// files is what such a visit left on disk at its deadline.
	files       []byte
	filesDigest string
	// restored is what the last new visit started from.
	restored    []byte
	pendingTurn bool
	// abortUnreachable fails Abort; abortSealed makes it seal the usage.
	abortUnreachable, abortSealed bool
	corruptReceipt                func(*Receipt)
	charge                        budget.TrustedUsage
	// refuse makes Prepare refuse every launch with it, as a placement
	// whose run ended before its sandbox started does.
	refuse error
}

func newPlacement(data []byte, digest string) *fakePlacement {
	return &fakePlacement{data: data, digest: digest, records: map[string]Observation{}, charge: budget.TrustedUsage{Units: visitUnits, CostMicros: visitCost}}
}

// usage is a sealed receipt's usage for l: the charge for testCapability and
// none for every other capability l grants.
func (p *fakePlacement) usage(l Launch) map[string]budget.TrustedUsage {
	usage := map[string]budget.TrustedUsage{testCapability: p.charge}
	for name := range l.Allowances {
		if name != testCapability {
			usage[name] = budget.TrustedUsage{}
		}
	}
	return usage
}
func (p *fakePlacement) Prepare(_ context.Context, l Launch, data []byte) (Incarnation, error) {
	p.prepareCalls++
	if p.refuse != nil {
		return Incarnation{}, p.refuse
	}
	if l.CheckpointDigest == "" && len(data) == 0 || l.CheckpointDigest != "" && l.CheckpointDigest != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return Incarnation{}, errors.New("wrong checkpoint")
	}
	if o, ok := p.records[l.AllocationID]; ok {
		if !SameLaunch(l, o.Launch) {
			return Incarnation{}, errors.New("conflict")
		}
		if o.State == PlacementPreparing {
			o.State = PlacementPrepared
			p.records[l.AllocationID] = o
		}
		return o.Incarnation, nil
	}
	p.prepared++
	p.restored = data
	i := Incarnation{ExecutionID: l.AllocationID, ResourceUID: uuid.NewString()}
	p.records[l.AllocationID] = Observation{Launch: l, Incarnation: i, State: PlacementPrepared}
	if p.partialPrepare {
		o := p.records[l.AllocationID]
		o.State = PlacementPreparing
		p.records[l.AllocationID] = o
		return Incarnation{}, errors.New("restore helper failed after resource preparation")
	}
	if p.lostPrepare {
		p.lostPrepare = false
		return Incarnation{}, errors.New("lost prepare reply")
	}
	return i, nil
}
func (p *fakePlacement) Activate(_ context.Context, l Launch, i Incarnation) error {
	o, ok := p.records[l.AllocationID]
	if !ok || !SameLaunch(l, o.Launch) || o.Incarnation != i {
		return errors.New("unknown execution")
	}
	if o.State == PlacementActive {
		return nil
	}
	if o.State != PlacementPrepared {
		return errors.New("not inert")
	}
	if p.failActivate {
		return errors.New("activation refused")
	}
	p.activated++
	o.State = PlacementActive
	p.records[l.AllocationID] = o
	if p.lostActivate {
		p.lostActivate = false
		return errors.New("lost activation reply")
	}
	return nil
}
func (p *fakePlacement) OpenDialog(context.Context, Launch, Incarnation) (string, error) {
	if p.asked != nil {
		p.asked()
	}
	return p.dialog, p.dialogErr
}
func (p *fakePlacement) LeavesOut(context.Context, Launch, Incarnation) (*workspace.Omissions, error) {
	return p.leavesOut, p.dialogErr
}
func (p *fakePlacement) Inspect(_ context.Context, l Launch) (Observation, error) {
	p.inspections++
	if p.inspectErr != nil {
		return Observation{}, p.inspectErr
	}
	if o, ok := p.records[l.AllocationID]; ok {
		return o, nil
	}
	return Observation{Launch: l, State: PlacementAbsent}, nil
}
func (p *fakePlacement) CannotStop(context.Context, Launch, Incarnation) error {
	if p.stopRefused {
		return nil
	}
	return p.cannotStop
}

func (p *fakePlacement) Stop(_ context.Context, l Launch, i Incarnation) (Stopped, error) {
	if p.stopRefused {
		return Stopped{}, p.cannotStop
	}
	if p.unknownStop {
		return Stopped{}, errors.New("unreachable placement")
	}
	if p.pendingTurn {
		return Stopped{}, fmt.Errorf("fixture: %w", &harness.NativeTurnPending{Waiting: "the current turn"})
	}
	if p.saveFails {
		return Stopped{}, fmt.Errorf("%w: fixture: the helper did not say which release it is", ErrSaveFailed)
	}
	o, ok := p.records[l.AllocationID]
	if !ok || o.Incarnation != i || !SameLaunch(o.Launch, l) {
		return Stopped{}, errors.New("stale execution")
	}
	if p.unsealed {
		return Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: l.ThreadID}, ErrUsageUnsealed
	}
	if o.Stopped != nil {
		return *o.Stopped, nil
	}
	p.stopped++
	r := &Receipt{Launch: l, Incarnation: i, Usage: p.usage(l)}
	if p.corruptReceipt != nil {
		p.corruptReceipt(r)
	}
	if p.missingUsage {
		r = nil
	}
	stopped := Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: cmp.Or(p.moved, l.ThreadID, testThread), Receipt: r, Checkpoint: p.data, CheckpointDigest: p.digest}
	if p.turnless && l.ThreadID == "" {
		stopped.ThreadID, stopped.Checkpoint, stopped.CheckpointDigest = "", p.files, p.filesDigest
	}
	o.State = PlacementStopped
	o.Stopped = &stopped
	p.records[l.AllocationID] = o
	if p.lostStop {
		p.lostStop = false
		return Stopped{}, errors.New("lost stop reply")
	}
	return stopped, nil
}
func (p *fakePlacement) Abort(_ context.Context, l Launch, i Incarnation) (Observation, error) {
	o, ok := p.records[l.AllocationID]
	if !ok || o.Incarnation != i || !SameLaunch(l, o.Launch) {
		return Observation{}, errors.New("stale abort")
	}
	if p.abortUnreachable {
		return Observation{}, errors.New("unreachable placement")
	}
	p.aborted++
	o.State = PlacementStopped
	o.Stopped = nil
	if p.abortSealed {
		receipt := &Receipt{Launch: l, Incarnation: i, Usage: p.usage(l)}
		o.Stopped = &Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: l.ThreadID, Receipt: receipt}
	}
	p.records[l.AllocationID] = o
	return o, nil
}

// fixtureArtifact is the stopped checkpoint every test starts from. Its Git
// capture is slow, so it is built once per test binary.
var fixtureArtifact struct {
	once   sync.Once
	built  bool
	data   []byte
	digest string
}

func artifact(t *testing.T) ([]byte, string) {
	t.Helper()
	fixtureArtifact.once.Do(func() {
		fixtureArtifact.data, fixtureArtifact.digest = buildArtifact(t, testThread)
		fixtureArtifact.built = true
	})
	if !fixtureArtifact.built {
		t.Fatal("fixture checkpoint failed to build in another test")
	}
	return bytes.Clone(fixtureArtifact.data), fixtureArtifact.digest
}

func buildArtifact(t *testing.T, thread string) ([]byte, string) {
	t.Helper()
	repo, home := testutil.PrivateDir(t), testutil.PrivateDir(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid"}
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture Git: %v %s", err, data)
		}
	}
	run("init", "--quiet", "--template=", "-b", "main")
	if err := testutil.WriteFile(filepath.Join(repo, "note"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("-c", "maintenance.auto=false", "commit", "--quiet", "-m", "Fixture")
	state := harness.CodexState{ThreadID: thread, Path: "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + thread + ".jsonl", Rollout: []byte(`{"type":"session_meta","payload":{"id":"` + thread + `","cli_version":"0.161.0","cwd":"/workspace"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"fixture-turn"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"fixture-turn"}}
`)}
	if err := testutil.WriteUnder(home, state.Path, state.Rollout); err != nil {
		t.Fatal(err)
	}
	data, meta, err := savedsession.Capture(context.Background(), harness.NativeCodex, home, repo, thread, nil, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	return data, meta.SHA256
}

// Fixture allowance and charges. setup's first visit seals seed usage; every
// later visit seals visit usage unless a test sets another charge.
const (
	testAllowanceUnits = 20
	testAllowanceCost  = 100
	seedUnits          = 2
	seedCost           = 3
	visitUnits         = 5
	visitCost          = 7
	// Remaining after the seed visit, and after one more charged visit.
	afterSeedUnits  = testAllowanceUnits - seedUnits
	afterSeedCost   = testAllowanceCost - seedCost
	afterVisitUnits = afterSeedUnits - visitUnits
	afterVisitCost  = afterSeedCost - visitCost
)

// seed is the stopped first visit that setup leaves behind.
type seed struct {
	Source  Launch
	Stopped Stopped
	Input   []byte
}

// setup returns an idle execution whose first local visit ran and stopped with
// seedUsage sealed, so later moves start from a committed checkpoint. Placement
// counters are reset afterwards.
func setup(t *testing.T, includeIgnored ...string) (*Coordinator, string, *fakePlacement, *fakePlacement, seed) {
	t.Helper()
	data, digest := artifact(t)
	local, remote := newPlacement(data, digest), newPlacement(data, digest)
	dir := filepath.Join(testutil.PrivateDir(t), "journal")
	c, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	source := Launch{
		Harness:      harness.NativeCodex,
		ExecutionID:  uuid.NewString(),
		OperationID:  uuid.NewString(),
		AllocationID: uuid.NewString(),
		Epoch:        1,
		Placement:    testLocal,
		// The execution resumes the fixture conversation from its checkpoint.
		ThreadID:          testThread,
		CheckpointDigest:  digest,
		InstructionDigest: strings.Repeat("a", 64),
		Deadline:          time.Now().Add(time.Hour).UTC(),
		Allowances: map[string]Allowance{testCapability: {
			Units:      Limit{Bounded: true, Value: testAllowanceUnits},
			CostMicros: Limit{Bounded: true, Value: testAllowanceCost},
		}},
		IncludeIgnored: includeIgnored,
	}
	return c, dir, local, remote, seedExecution(t, c, local, source, data)
}

// seedExecution creates source's execution, runs its first visit on local and
// stops it with seedUsage, then resets local's counters.
func seedExecution(t *testing.T, c *Coordinator, local *fakePlacement, source Launch, data []byte) seed {
	t.Helper()
	if _, err := c.Create(source, data, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Recover(t.Context(), source.ExecutionID); err != nil {
		t.Fatal(err)
	}
	charge := local.charge
	local.charge = budget.TrustedUsage{Units: seedUnits, CostMicros: seedCost}
	r, err := c.Finalize(t.Context(), source.ExecutionID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	local.charge = charge
	local.prepared, local.activated, local.stopped, local.prepareCalls = 0, 0, 0, 0
	first := r.Visits[0]
	stopped := Stopped{Launch: first.Launch, Incarnation: first.Incarnation, ActualStopped: true, ThreadID: r.ThreadID, Receipt: first.Receipt, Checkpoint: data, CheckpointDigest: first.CheckpointDigest}
	return seed{Source: source, Stopped: stopped, Input: data}
}

func TestIgnoredSelectionSurvivesEveryMoveAndCannotAmendSeed(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t, testIgnoredFile)
	for _, destination := range []string{testRemote, testLocal, testRemote} {
		r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), destination)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(r.IncludeIgnored, ",") != testIgnoredFile || strings.Join(r.Active.Launch.IncludeIgnored, ",") != testIgnoredFile {
			t.Fatal("move dropped the approved ignored file selection")
		}
		for _, visit := range r.Visits {
			if strings.Join(visit.Launch.IncludeIgnored, ",") != testIgnoredFile || strings.Join(visit.Receipt.Launch.IncludeIgnored, ",") != testIgnoredFile {
				t.Fatal("retained sealed visit lost the ignored file selection")
			}
		}
	}
	start.Source.IncludeIgnored = []string{"other.bin"}
	if _, err := c.Create(start.Source, start.Input, ""); err == nil {
		t.Fatal("import retry changed immutable ignored file selection")
	}
}
func TestRoundTripMaintainsOriginalAuthorityAndReceipts(t *testing.T) {
	c, dir, local, remote, start := setup(t)
	ctx := context.Background()
	remoteOp, localOp := uuid.NewString(), uuid.NewString()
	r, err := c.Move(ctx, start.Source.ExecutionID, remoteOp, testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseActive || r.Epoch != 2 {
		t.Fatalf("first move: phase %s epoch %d, want active epoch 2", r.Phase, r.Epoch)
	}
	if got := r.Remaining[testCapability]; got.Units.Value != afterSeedUnits || got.CostMicros.Value != afterSeedCost {
		t.Fatalf("remaining after first move = %+v, want %d units and %d micros", got, afterSeedUnits, afterSeedCost)
	}
	if !r.Active.Launch.Deadline.Equal(start.Source.Deadline) || r.Active.Launch.InstructionDigest != start.Source.InstructionDigest || r.Active.Launch.ThreadID != testThread {
		t.Fatal("authority widened or identity replaced")
	}
	if _, err = c.Move(ctx, r.ID, remoteOp, testRemote); err != nil {
		t.Fatal(err)
	}
	if remote.activated != 1 {
		t.Fatal("replay launched another execution")
	}
	r, err = c.Move(ctx, r.ID, localOp, testLocal)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseActive || r.Epoch != 3 {
		t.Fatalf("return trip: phase %s epoch %d, want active epoch 3", r.Phase, r.Epoch)
	}
	if got := r.Remaining[testCapability]; got.Units.Value != afterVisitUnits || got.CostMicros.Value != afterVisitCost {
		t.Fatalf("remaining after return trip = %+v, want %d units and %d micros", got, afterVisitUnits, afterVisitCost)
	}
	if remote.stopped != 1 || local.activated != 1 {
		t.Fatalf("remote stops = %d, local activations = %d; want 1 each", remote.stopped, local.activated)
	}
	if _, err = c.Create(start.Source, start.Input, ""); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.Inspect(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Epoch != 3 || got.Remaining[testCapability].Units.Value != afterVisitUnits || got.Active.Incarnation != r.Active.Incarnation {
		t.Fatalf("durable recovery: %+v", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, got.Checkpoint.Path))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := checkpoint.Inspect(data, testMaxCheckpoint)
	if err != nil || meta.SHA256 != start.Stopped.CheckpointDigest {
		t.Fatal("lost committed checkpoint")
	}
}
func TestLostRepliesRecoverSameAllocation(t *testing.T) {
	for _, stage := range []string{"prepare", "activate"} {
		t.Run(stage, func(t *testing.T) {
			c, dir, local, remote, start := setup(t)
			if stage == "prepare" {
				remote.lostPrepare = true
			} else {
				remote.lostActivate = true
			}
			r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
			if err == nil {
				t.Fatal("fixture did not lose reply")
			}
			allocation := r.Operations[len(r.Operations)-1].Launch.AllocationID
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			got, err := reopened.Recover(context.Background(), r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Active == nil || got.Active.Launch.AllocationID != allocation || got.Epoch != 2 || remote.prepared != 1 || remote.activated != 1 {
				t.Fatalf("duplicate/lost allocation: %+v", got)
			}
		})
	}
}

func TestPartialPreparationRecoversThroughExplicitPrepareWithoutReplacingIncarnation(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	remote.partialPrepare = true
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err == nil || r.Phase != PhasePreparing {
		t.Fatalf("expected retained incomplete preparation: %+v %v", r, err)
	}
	allocation := r.Operations[len(r.Operations)-1].Launch.AllocationID
	exact := remote.records[allocation].Incarnation
	remote.partialPrepare = false
	r, err = c.Recover(t.Context(), r.ID)
	if err != nil || r.Phase != PhaseActive || r.Active == nil || r.Active.Incarnation != exact ||
		remote.prepareCalls != 2 || remote.prepared != 1 || remote.activated != 1 {
		t.Fatalf("partial preparation recovery changed or admitted unprepared resources: %+v %v", r, err)
	}
}

func TestPartialPreparationCancellationNeverRetriesFailedRestoreOrRefundsUnknownUsage(t *testing.T) {
	t.Parallel()
	for name, identityKnown := range map[string]bool{"observed": true, "unobserved": false} {
		t.Run(name, func(t *testing.T) {
			c, _, _, remote, start := setup(t)
			remote.partialPrepare = true
			r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testRemote)
			if err == nil {
				t.Fatal("incomplete preparation hidden")
			}
			allocation := r.Operations[len(r.Operations)-1].Launch.AllocationID
			if !identityKnown {
				o := remote.records[allocation]
				o.Incarnation = Incarnation{}
				remote.records[allocation] = o
			}
			r, err = c.Cancel(t.Context(), r.ID, uuid.NewString(), nil)
			if identityKnown {
				if err != nil || remote.aborted != 1 || r.Phase != PhaseUnknownUsage || r.Active == nil || !r.Active.ActualStopped {
					t.Fatalf("exact partial preparation not stopped: %+v %v", r, err)
				}
			} else if err == nil || remote.aborted != 0 || r.Phase != PhaseUnknownStop {
				t.Fatalf("unobserved resource accepted as stopped: %+v %v", r, err)
			}
			if remote.prepareCalls != 1 || remote.activated != 0 || r.Remaining[testCapability].Units.Value != afterSeedUnits ||
				r.Checkpoint.Metadata.SHA256 != start.Stopped.CheckpointDigest {
				t.Fatal("cancellation retried restore, activated destination, refunded unknown usage or replaced checkpoint")
			}
		})
	}
}
func TestUnknownStopOrUsagePreventsNextWriter(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*fakePlacement){
		"unreachable":  func(p *fakePlacement) { p.unknownStop = true },
		"missing seal": func(p *fakePlacement) { p.missingUsage = true },
		"negative": func(p *fakePlacement) {
			p.corruptReceipt = func(r *Receipt) { r.Usage[testCapability] = budget.TrustedUsage{Units: -1} }
		},
		"excess": func(p *fakePlacement) {
			p.corruptReceipt = func(r *Receipt) { r.Usage[testCapability] = budget.TrustedUsage{Units: 19} }
		},
		"wrong allocation": func(p *fakePlacement) {
			p.corruptReceipt = func(r *Receipt) { r.Launch.AllocationID = uuid.NewString() }
		},
		"incomplete": func(p *fakePlacement) {
			p.corruptReceipt = func(r *Receipt) { r.Usage = map[string]budget.TrustedUsage{} }
		},
	}
	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			c, _, local, remote, start := setup(t)
			r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
			if err != nil {
				t.Fatal(err)
			}
			configure(remote)
			got, err := c.Move(context.Background(), r.ID, uuid.NewString(), testLocal)
			if err == nil {
				t.Fatal("accepted unknown usage/stop")
			}
			if got.Active == nil || got.Remaining[testCapability].Units.Value != afterSeedUnits || local.prepared != 0 || got.Phase != PhaseUnknownStop && got.Phase != PhaseUnknownUsage {
				t.Fatalf("released encumbered capacity: %+v", got)
			}
		})
	}
}
func TestCancellationPersistsBeforeAbortAndNeverRefundsUnknownUsage(t *testing.T) {
	t.Parallel()
	c, _, local, remote, start := setup(t)
	r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err != nil {
		t.Fatal(err)
	}
	cancelOp := uuid.NewString()
	r, err = c.Cancel(context.Background(), r.ID, cancelOp, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != PhaseUnknownUsage || r.CancelOperation == "" || r.Active == nil || !r.Active.ActualStopped || r.Remaining[testCapability].Units.Value != afterSeedUnits || remote.aborted != 1 {
		t.Fatalf("cancel refund/fence: %+v", r)
	}
	if _, err = c.Move(context.Background(), r.ID, uuid.NewString(), testLocal); err == nil {
		t.Fatal("activated after cancellation")
	}
	if local.prepared != 0 {
		t.Fatal("destination prepared after cancellation")
	}
	if _, err = c.Cancel(context.Background(), r.ID, uuid.NewString(), nil); err == nil {
		t.Fatal("accepted conflicting cancel")
	}
}
func TestLimitsAndReplayIntent(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	changed := start
	changed.Source = sourceCopy(start.Source)
	changed.Source.Allowances[testCapability] = Allowance{Units: Limit{Bounded: true, Value: 21}, CostMicros: Limit{Bounded: true, Value: 100}}
	if _, err := c.Create(changed.Source, start.Input, ""); err == nil {
		t.Fatal("accepted widened seed")
	}
	op := uuid.NewString()
	r, err := c.Move(context.Background(), start.Source.ExecutionID, op, testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Move(context.Background(), r.ID, op, testLocal); err == nil {
		t.Fatal("accepted replay destination change")
	}
	remote.charge = budget.TrustedUsage{Units: afterSeedUnits, CostMicros: afterSeedCost}
	got, err := c.Move(context.Background(), r.ID, uuid.NewString(), testLocal)
	if err == nil {
		t.Fatal("exhausted bounded allowance became unlimited")
	}
	if got.Remaining[testCapability].Units != (Limit{Bounded: true, Value: 0}) || got.Active != nil {
		t.Fatalf("exhaustion state: %+v", got)
	}
	if err := spendable(map[string]Allowance{testCapability: {Units: Limit{}, CostMicros: Limit{}}}); err != nil {
		t.Fatal("unbounded mistaken for exhausted")
	}
}
func sourceCopy(source Launch) Launch {
	source.Allowances = cloneAllowances(source.Allowances)
	return source
}
func TestPrivateJournalAndCorruptionFailClosed(t *testing.T) {
	t.Parallel()
	c, dir, local, remote, start := setup(t)
	if other, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint); err == nil {
		_ = other.Close()
		t.Fatal("two journal owners")
	}
	for _, path := range []string{dir, filepath.Join(dir, "checkpoints"), filepath.Join(dir, "owner.lock"), filepath.Join(dir, start.Source.ExecutionID+".json")} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := privatefs.Check(path, info.IsDir()); err != nil {
			t.Fatalf("private journal became public: %v", err)
		}
	}
	record, err := c.Inspect(start.Source.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	record.Remaining[testCapability] = Allowance{}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err = testutil.WriteFile(filepath.Join(dir, record.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Recover(context.Background(), record.ID); err == nil {
		t.Fatal("corrupt journal refunded capacity")
	}
	if remote.prepared != 0 {
		t.Fatal("corrupt journal activated placement")
	}
}

func TestConcurrentReplayHasOneWriter(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	op := uuid.NewString()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.Move(context.Background(), start.Source.ExecutionID, op, testRemote)
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	r, err := c.Inspect(start.Source.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if remote.prepared != 1 || remote.activated != 1 || r.Active == nil || r.Epoch != 2 {
		t.Fatalf("concurrent replay duplicated writer: %+v", r)
	}
}
func TestUnknownUsageCancellationSurvivesReopen(t *testing.T) {
	c, dir, local, remote, start := setup(t)
	r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Cancel(context.Background(), r.ID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, map[string]Placement{testLocal: local, testRemote: remote}, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	// Recovery that cannot finalize usage says what it is waiting for.
	got, err := reopened.Recover(context.Background(), r.ID)
	if err == nil || !strings.Contains(err.Error(), "usage is not finalized") {
		t.Fatalf("recover reported no wait: %v", err)
	}
	if got.Phase != PhaseUnknownUsage || got.CancelOperation == "" || got.Active == nil || !got.Active.ActualStopped || got.Remaining[testCapability].Units.Value != afterSeedUnits {
		t.Fatalf("cancel recovery refunded unknown usage: %+v", got)
	}
}
func TestUnboundedKeyChangeIsStillAConflict(t *testing.T) {
	t.Parallel()
	if sameAllowances(map[string]Allowance{"model.inference": {}}, map[string]Allowance{"github.pullRequest": {}}) {
		t.Fatal("unbounded key change authorized another capability")
	}
	if CheckUsage(map[string]Allowance{"model.inference": {}}, map[string]budget.TrustedUsage{"github.pullRequest": {}}) == nil {
		t.Fatal("zero-charge receipt key change accepted")
	}
}

func TestLostStopReplyLeavesEscrowUntilSameReceiptRecovered(t *testing.T) {
	t.Parallel()
	c, _, local, remote, start := setup(t)
	r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err != nil {
		t.Fatal(err)
	}
	remote.lostStop = true
	r, err = c.Move(context.Background(), r.ID, uuid.NewString(), testLocal)
	if err == nil {
		t.Fatal("fixture did not lose stop reply")
	}
	if r.Phase != PhaseUnknownStop || r.Active == nil || r.Remaining[testCapability].Units.Value != afterSeedUnits || local.prepared != 0 {
		t.Fatalf("lost stop refunded escrow: %+v", r)
	}
	got, err := c.Recover(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != PhaseActive || got.Active.Launch.Placement != testLocal || got.Remaining[testCapability].Units.Value != afterVisitUnits || remote.stopped != 1 || local.activated != 1 {
		t.Fatalf("stop recovery repeated usage/activation: %+v", got)
	}
}
func TestCheckpointDigestMismatchCannotActivateDestination(t *testing.T) {
	t.Parallel()
	c, _, local, remote, start := setup(t)
	r, err := c.Move(context.Background(), start.Source.ExecutionID, uuid.NewString(), testRemote)
	if err != nil {
		t.Fatal(err)
	}
	remote.digest = strings.Repeat("b", 64)
	got, err := c.Move(context.Background(), r.ID, uuid.NewString(), testLocal)
	if err == nil {
		t.Fatal("accepted checkpoint with false digest")
	}
	if got.Active == nil || local.prepared != 0 || got.Remaining[testCapability].Units.Value != afterSeedUnits {
		t.Fatalf("bad checkpoint released source escrow: %+v", got)
	}
}
func TestExpiredOriginalDeadlinePreventsPreparation(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	id := start.Source.ExecutionID
	before, err := c.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	// The deadline passes on the coordinator's clock without waiting for it.
	c.now = func() time.Time { return start.Source.Deadline }
	r, err := c.Move(context.Background(), id, uuid.NewString(), testRemote)
	if !errors.Is(err, ErrDeadlinePassed) || r.Phase != PhaseIdle {
		t.Fatalf("move after the deadline: %s %v", r.Phase, err)
	}
	if remote.prepareCalls != 0 || remote.activated != 0 || remote.inspections != 0 {
		t.Fatal("expired session prepared a destination")
	}
	if stored, err := c.Inspect(id); err != nil || stored.Phase != PhaseIdle || len(stored.Operations) != len(before.Operations) {
		t.Fatalf("refused move was retained: %s %d operations %v", stored.Phase, len(stored.Operations), err)
	}
}

// A move records the profile as it is when the launch is created; a retry of
// that move sends the same archive even after the profile changed.
func TestMoveRetainsTheProfileOfItsLaunch(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	instructions := "First profile"
	c.SetProfileSource(func() ([]byte, string, error) {
		return agentprofile.Profile{Instructions: instructions}.Archive()
	})
	first, firstDigest, err := agentprofile.Profile{Instructions: instructions}.Archive()
	if err != nil {
		t.Fatal(err)
	}
	op := uuid.NewString()
	remote.lostPrepare = true
	if _, err = c.Move(t.Context(), start.Source.ExecutionID, op, testRemote); err == nil {
		t.Fatal("lost preparation hidden")
	}
	instructions = "Edited profile"
	r, err := c.Move(t.Context(), start.Source.ExecutionID, op, testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if r.Active.Launch.ProfileDigest != firstDigest {
		t.Fatalf("retried move profile = %s, want %s", r.Active.Launch.ProfileDigest, firstDigest)
	}
	retained, err := c.ProfileArchive(firstDigest)
	if err != nil || string(retained) != string(first) {
		t.Fatalf("retained profile: %v", err)
	}
	_, editedDigest, _ := agentprofile.Profile{Instructions: instructions}.Archive()
	r, err = c.Move(t.Context(), r.ID, uuid.NewString(), testLocal)
	if err != nil || r.Active.Launch.ProfileDigest != editedDigest {
		t.Fatalf("next move profile = %s, %v", r.Active.Launch.ProfileDigest, err)
	}
}
