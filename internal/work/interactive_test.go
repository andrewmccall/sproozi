package work

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

func interactiveRequest() Submit {
	return Submit{RequestID: uuid.NewString(), Repository: repositorySproozi, Harness: harness.NativeCodex,
		Executor: executorKubernetes, Mode: ModeInteractive}
}

func openOwner(t *testing.T, c Config) *Owner {
	t.Helper()
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// startInteractive submits an interactive session and waits until it runs.
func startInteractive(t *testing.T, o *Owner, q Submit) View {
	t.Helper()
	v, err := submitRetained(t, o, CallerHome, q)
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != ModeInteractive {
		t.Fatalf("submission lost its mode: %+v", v)
	}
	return waitPhase(t, o, v.ID, phaseActive)
}

func code(err error) profile.Code {
	if err == nil {
		return ""
	}
	return OutcomeCode(err)
}

// A Claude Code executor runs interactive sessions, and refuses another
// harness's. Its tasks are in claude_task_test.go.
func TestClaudeExecutorRunsInteractiveSessionsAndRefusesCodex(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.Harness = harness.NativeClaude
	o := openOwner(t, c)

	q := interactiveRequest()
	q.Harness = harness.NativeClaude
	v := startInteractive(t, o, q)
	if v.Harness != harness.NativeClaude {
		t.Fatalf("interactive session lost its harness: %+v", v)
	}
	p.mu.Lock()
	launched := p.launches[0]
	p.mu.Unlock()
	if launched.Harness != harness.NativeClaude || launched.Task != "" || launched.ThreadID != "" {
		t.Fatalf("Claude first visit launched as %+v", launched)
	}

	if _, err := submitRetained(t, o, CallerHome, interactiveRequest()); code(err) != profile.CodeUnsupported {
		t.Fatalf("Codex session accepted by a Claude executor: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.launches) != 1 {
		t.Fatalf("refused submission launched: %d", len(p.launches))
	}
}

// Only executors for Codex and Claude Code are configurable.
func TestConfigAcceptsCodexAndClaudeExecutorsOnly(t *testing.T) {
	t.Parallel()
	c := fixtureConfig(t, filepath.Join(testutil.PrivateDir(t), "repository"), &fixturePlacement{})
	c.RetainedBytes = 2 * c.MaxCheckpointBytes
	for kind, valid := range map[harness.NativeKind]bool{harness.NativeCodex: true, harness.NativeClaude: true,
		"opencode": false, harness.NativeCopilot: false, "": false} {
		c.Harness = kind
		if err := c.validate(); (err == nil) != valid {
			t.Errorf("harness %q: %v", kind, err)
		}
	}
}

// An interactive session has no completion driver: it runs until its owner
// stops it, and the stop keeps its conversation.
func TestInteractiveSessionRunsUntilItsOwnerStopsIt(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.retry = backoff{first: time.Millisecond, limit: 2 * time.Millisecond}
	o := openOwner(t, c)
	q := interactiveRequest()
	v := startInteractive(t, o, q)
	if running := waitDriver(t, o, v.ID); running.Phase != phaseActive {
		t.Fatalf("an interactive session stopped by itself: %+v", running)
	}
	p.mu.Lock()
	stops, task := p.stops, p.launches[0].Task
	p.mu.Unlock()
	if stops != 0 || task != "" {
		t.Fatalf("an interactive session was driven as a task: stops=%d task=%q", stops, task)
	}
	op := uuid.NewString()
	stopped, err := o.Stop(t.Context(), v.ID, op)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Phase != PhaseRetained || stopped.CheckpointDigest != p.meta.SHA256 || stopped.Result != "" || stopped.Exit != nil {
		t.Fatalf("stopped interactive session: %+v", stopped)
	}
	again, err := o.Stop(t.Context(), v.ID, op)
	if err != nil || again.Phase != PhaseRetained {
		t.Fatalf("stop replay: %+v %v", again, err)
	}
	if _, err = o.Stop(t.Context(), v.ID, q.RequestID); code(err) != profile.CodeConflict {
		t.Fatalf("the submission's request reused as a stop: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stops != 1 {
		t.Fatalf("stop replay stopped again: %d", p.stops)
	}
}

// An executor with no limits gives none to the sessions and tasks it owns, and
// their usage is still finalized and leaves with a pull (ADR 0051).
func TestOwnedWorkRunsWithoutLimitsWhenTheExecutorHasNone(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.Allowances = map[string]session.Allowance{fixtureModel: {}, "mcp.deepwiki": {}, "kubernetes.read": {}}
	o := openOwner(t, c)
	task := waitPhase(t, o, submit(t, o).ID, phaseRetained)
	interactive := startInteractive(t, o, interactiveRequest())
	if _, err := o.Stop(t.Context(), interactive.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{task.ID, interactive.ID} {
		export, err := o.BeginExport(t.Context(), id, uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		if err = ValidateExport(export, testLimit); err != nil {
			t.Fatalf("export of work with no limits: %v", err)
		}
		if export.Stopped.Receipt.Usage[fixtureModel].Units != 7 {
			t.Fatalf("finalized usage: %+v", export.Stopped.Receipt.Usage)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.launches) != 2 {
		t.Fatalf("%d launches, want the task's and the session's", len(p.launches))
	}
	for _, launch := range p.launches {
		if !maps.Equal(launch.Allowances, c.Allowances) {
			t.Fatalf("owned work got a limit: %+v", launch.Allowances)
		}
	}
}

// Of two requests with one stop operation, the refused one leaves the binding
// of the one that stops the session, so a replay never stops a later execution.
func TestARefusedStopKeepsTheBindingOfTheOneThatProceeds(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	operation := uuid.NewString()
	show := func(dialog string) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.dialog = dialog
	}
	var o *Owner
	var second error
	armed := false
	c.interleave = func(step, id string) {
		if step != stepStopBound || !armed {
			return
		}
		armed = false
		show("an open dialog to be closed")
		_, second = o.Stop(t.Context(), id, operation)
		show("")
	}
	o = openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	armed = true
	stopped, err := o.Stop(t.Context(), v.ID, operation)
	if err != nil || stopped.Phase != PhaseRetained || OutcomeCode(second) != profile.CodeDialogOpen {
		t.Fatalf("stops: %s %v, and the refused one %v", stopped.Phase, err, second)
	}
	bound := func(when string) {
		t.Helper()
		r, err := o.read(v.ID)
		if err != nil || r.Operations[operation].Execution != v.ExecutionID {
			t.Fatalf("%s the operation is bound to %+v, want %s: %v", when, r.Operations[operation], v.ExecutionID, err)
		}
	}
	bound("after both requests")
	// The refused request may end last.
	if err = o.settleStopBinding(v.ID, v.ExecutionID, operation, true); err != nil {
		t.Fatal(err)
	}
	bound("after a late refusal")
}

// A stop refused for an open dialog leaves the session running and spends
// none of its operations: the same one stops it once the dialog is closed.
func TestAnOpenDialogRefusesAnInteractiveStop(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	show := func(dialog string) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.dialog = dialog
	}
	show("an open dialog to be closed")
	op := uuid.NewString()
	if _, err := o.Stop(t.Context(), v.ID, op); code(err) != profile.CodeDialogOpen {
		t.Fatalf("stop with an open dialog: %v", err)
	}
	if r, err := o.read(v.ID); err != nil || len(r.Operations) != 0 || r.Problem != "" {
		t.Fatalf("the refused stop changed the session: %+v %v", r, err)
	}
	if running, err := o.Info(t.Context(), v.ID); err != nil || running.Phase != phaseActive {
		t.Fatalf("session after the refused stop: %+v %v", running, err)
	}
	show("")
	if stopped, err := o.Stop(t.Context(), v.ID, op); err != nil || stopped.Phase != PhaseRetained {
		t.Fatalf("stop once the dialog is closed: %+v %v", stopped, err)
	}
}

// A stop of a stopped session reports it stopped and binds nothing, so any
// number of them succeed and leave the session's operations for resume. It
// still clears the session's recorded problem, as every stop does.
func TestStopsOfAStoppedSessionKeepSucceeding(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	before, err := o.read(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for stops := 1; stops <= maxOperations; stops++ {
		stopped, err := o.Stop(t.Context(), v.ID, uuid.NewString())
		if err != nil || stopped.Phase != PhaseRetained {
			t.Fatalf("stop %d of a stopped session: %+v %v (code %s)", stops, stopped, err, code(err))
		}
	}
	after, err := o.read(v.ID)
	if err != nil || len(after.Operations) != len(before.Operations) {
		t.Fatalf("stops of a stopped session bound %d operations: %v", len(after.Operations)-len(before.Operations), err)
	}
	o.setProblem(v.ID, problemExpired)
	if stopped, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil || stopped.Problem != "" {
		t.Fatalf("stop of a stopped session kept its problem: %q %v", stopped.Problem, err)
	}
	if _, err = o.Resume(t.Context(), v.ID, uuid.NewString(), ""); err != nil {
		t.Fatalf("resume after stops of a stopped session: %v (code %s)", err, code(err))
	}
}

// A harness that exited with a failure leaves the session failed, with its
// exit.
func TestInteractiveSessionWhoseHarnessFailedStopsAsFailed(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	p.mu.Lock()
	p.exited = map[string]bool{v.AllocationID: true}
	p.exit = &session.Exit{Code: 2, Cause: harness.NativeExitSelf, Output: "boom"}
	p.mu.Unlock()
	stopped, err := o.Stop(t.Context(), v.ID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Phase != PhaseFailed || stopped.Exit == nil || stopped.Exit.Code != 2 || stopped.Exit.Output != "boom" {
		t.Fatalf("failed exit not reported: %+v", stopped)
	}
}

// The exit sweep stops a session whose harness ended on its own, through the
// ordinary stop, and reports its exit.
func TestExitSweepStopsAnInteractiveSessionWhoseHarnessEnded(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.exitInterval = 5 * time.Millisecond
	o := openOwner(t, c)
	task := submit(t, o)
	waitPhase(t, o, task.ID, phaseRetained)
	v := startInteractive(t, o, interactiveRequest())
	p.mu.Lock()
	p.exited = map[string]bool{v.AllocationID: true}
	p.exit = &session.Exit{Code: 1, Cause: harness.NativeExitSelf}
	p.mu.Unlock()
	failed := waitPhase(t, o, v.ID, PhaseFailed)
	if failed.Exit == nil || failed.Exit.Code != 1 || failed.CheckpointDigest != p.meta.SHA256 {
		t.Fatalf("exit not reported: %+v", failed)
	}
}

// Sessions that reach their deadline together each have minutes to be saved:
// one whose stop takes long holds up no other's.
func TestExitSweepStopsSessionsBesideOneWhoseStopIsSlow(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.exitInterval = 5 * time.Millisecond
	o := openOwner(t, c)
	slow, other := startInteractive(t, o, interactiveRequest()), startInteractive(t, o, interactiveRequest())
	release := make(chan struct{})
	p.mu.Lock()
	p.exit = &session.Exit{Code: 137, Cause: harness.NativeExitDeadline, Deadline: true}
	p.heldStop, p.stopStarted = release, make(chan struct{}, 1)
	started := p.stopStarted
	p.exited = map[string]bool{slow.AllocationID: true}
	p.mu.Unlock()
	<-started
	p.mu.Lock()
	p.heldStop, p.stopStarted = nil, nil
	p.exited[other.AllocationID] = true
	p.mu.Unlock()
	// Its status can say whether the deadline interrupted the last turn.
	if saved := waitPhase(t, o, other.ID, PhaseRetained); saved.Exit == nil || !saved.Exit.Deadline || saved.CheckpointInfo == nil {
		t.Errorf("saved at its deadline: %+v", saved)
	}
	close(release)
	waitPhase(t, o, slow.ID, PhaseRetained)
}

// A save that failed at the deadline is repeated while the sandbox is held for
// it, by this executor or the next, and once more after that.
func TestAFailedSaveAtTheDeadlineIsRepeated(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		restart bool
		after   time.Duration
		// failing is whether saving still fails at first after the deadline.
		failing bool
		want    Phase
	}{
		{"within the hold", false, time.Minute, false, PhaseRetained},
		{"by a restarted executor", true, time.Minute, false, PhaseRetained},
		{"more than once within the hold", false, time.Minute, true, PhaseRetained},
		{"once after the hold", false, time.Hour, false, PhaseRetained},
		{"not twice after the hold", false, time.Hour, true, phaseUnknownStop},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, p := fixture(t)
				c.MaxDuration = time.Hour
				o := openOwner(t, c)
				q := interactiveRequest()
				q.MaxDuration = "10m"
				v, err := o.SubmitAs(t.Context(), CallerHome, q)
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				fails := func(fail bool) {
					p.mu.Lock()
					defer p.mu.Unlock()
					p.missingFence = fail
				}
				fails(true)
				if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err == nil {
					t.Fatal("an unproven stop succeeded")
				}
				if test.restart {
					if err := o.Close(); err != nil {
						t.Fatal(err)
					}
				}
				fails(test.failing)
				time.Sleep(time.Until(v.Deadline) + test.after)
				if test.restart {
					o = openOwner(t, c)
				}
				synctest.Wait()
				time.Sleep(2 * exitWatchInterval)
				synctest.Wait()
				fails(false)
				time.Sleep(2 * exitWatchInterval)
				synctest.Wait()
				if got, err := o.Info(t.Context(), v.ID); err != nil || got.Phase != test.want {
					t.Fatalf("phase %s, want %s: %v", got.Phase, test.want, err)
				}
			})
		})
	}
}

// An interactive session the coordinator could not settle before its deadline
// waits for "recover"; the executor does not retry it by itself.
func TestInteractiveSessionIsNotRecoveredAutomatically(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.retry = backoff{first: time.Millisecond, limit: 2 * time.Millisecond}
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	p.mu.Lock()
	p.missingFence = true
	p.mu.Unlock()
	if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err == nil {
		t.Fatal("an unproven stop succeeded")
	}
	// A driver the stop started would be registered by now, so waitDriver
	// waits for it, and any retry it made shows in the stop count.
	if got := waitDriver(t, o, v.ID); got.Phase != phaseUnknownStop {
		t.Fatalf("phase=%s", got.Phase)
	}
	p.mu.Lock()
	stops := p.stops
	p.missingFence = false
	p.mu.Unlock()
	if stops != 1 {
		t.Fatalf("an interactive session was recovered automatically: %d stops", stops)
	}
	recovered, err := o.Recover(t.Context(), v.ID)
	if err != nil || recovered.Phase != PhaseRetained {
		t.Fatalf("recover: %+v %v", recovered, err)
	}
}

// Resume starts a new execution of the session from its checkpoint, with a
// fresh deadline and allowance, bound to its operation.
func TestResumeStartsAFreshExecutionOfTheSession(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	stopOp := uuid.NewString()
	if _, err := o.Stop(t.Context(), v.ID, stopOp); err != nil {
		t.Fatal(err)
	}
	first, err := c.Coordinator.Inspect(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	op := uuid.NewString()
	resumed, err := o.Resume(t.Context(), v.ID, op, "")
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ID != v.ID || resumed.ExecutionID == v.ID || !CanonicalID(resumed.ExecutionID) {
		t.Fatalf("resume did not start a new execution of the session: %+v", resumed)
	}
	execution, err := c.Coordinator.Inspect(resumed.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if execution.Session != v.ID || execution.Operations[0].ID != op || !execution.Deadline.After(first.Deadline) ||
		!maps.Equal(execution.Remaining, c.Allowances) || execution.ThreadID != testThread {
		t.Fatalf("resumed execution: %+v", execution)
	}
	if again, err := o.Resume(t.Context(), v.ID, op, ""); err != nil || again.ExecutionID != resumed.ExecutionID {
		t.Fatalf("resume replay: %+v %v", again, err)
	}
	active := waitPhase(t, o, v.ID, phaseActive)
	if active.ExecutionID != resumed.ExecutionID {
		t.Fatalf("status names another execution: %+v", active)
	}
	p.mu.Lock()
	launch := p.launches[len(p.launches)-1]
	p.mu.Unlock()
	if launch.ExecutionID != resumed.ExecutionID || launch.ThreadID != testThread || launch.CheckpointDigest != p.meta.SHA256 {
		t.Fatalf("resume did not continue the conversation: %+v", launch)
	}
	if _, err = o.Resume(t.Context(), v.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
		t.Fatalf("a running session resumed again: %v", err)
	}
	if _, err = o.Resume(t.Context(), v.ID, stopOp, ""); code(err) != profile.CodeConflict {
		t.Fatalf("a stop's operation resumed the session: %v", err)
	}
	if err = o.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openOwner(t, c)
	if again, err := reopened.Resume(t.Context(), v.ID, op, ""); err != nil || again.ExecutionID != resumed.ExecutionID {
		t.Fatalf("resume replay after a restart: %+v %v", again, err)
	}
	if stopped, err := reopened.Stop(t.Context(), v.ID, uuid.NewString()); err != nil || stopped.Phase != PhaseRetained ||
		stopped.ExecutionID != resumed.ExecutionID {
		t.Fatalf("stop of the resumed execution: %+v %v", stopped, err)
	}
}

// A resumed execution that has not started when its deadline passes is ended,
// not cancelled: the session stays stopped with the checkpoint its earlier
// execution committed, says why, and resumes (ADR 0060).
//
// The resumed execution's deadline is a minute ahead, so its refused
// preparation is seen before it however slow the machine; the coordinator,
// whose clock the driver judges deadlines by, then moves two minutes on.
// The owner's own deadline cap is an hour, so the last resume's deadline
// lies past that clock.
func TestResumeThatMissedItsDeadlineLeavesTheSessionResumable(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.MaxDuration = time.Hour
	var offset atomic.Int64
	c.Coordinator = reopenCoordinator(t, c, p, func() time.Time { return time.Now().Add(time.Duration(offset.Load())) })
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.refusePrepare = errors.New("node unavailable")
	p.mu.Unlock()
	late, err := o.Resume(t.Context(), v.ID, uuid.NewString(), "1m")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitDriver(t, o, v.ID); got.Phase != phasePreparing {
		t.Fatalf("resume whose preparation failed: %s %q", got.Phase, got.Problem)
	}
	p.mu.Lock()
	p.refusePrepare = nil
	p.mu.Unlock()
	offset.Store(int64(2 * time.Minute))
	if _, err = o.Recover(t.Context(), v.ID); err != nil {
		t.Fatal(err)
	}
	ended := waitDriver(t, o, v.ID)
	if ended.Phase != PhaseRetained || !strings.Contains(ended.Problem, "deadline") {
		t.Fatalf("resume that missed its deadline: %s %q", ended.Phase, ended.Problem)
	}
	if execution, err := c.Coordinator.Inspect(late.ExecutionID); err != nil || execution.Phase != session.PhaseIdle ||
		execution.CancelOperation != "" || execution.Checkpoint.Metadata.SHA256 != p.meta.SHA256 {
		t.Fatalf("ended execution: %s %v", execution.Phase, err)
	}
	resumed, err := o.Resume(t.Context(), v.ID, uuid.NewString(), "")
	if err != nil || resumed.Problem != "" {
		t.Fatalf("resume after the deadline: %+v %v", resumed, err)
	}
	waitPhase(t, o, v.ID, phaseActive)
}

// reopenCoordinator replaces the coordinator fixtureConfig opened for c,
// whose only placement is p, with one on the same journal that judges
// deadlines by now. Call it before the owner opens.
func reopenCoordinator(t *testing.T, c Config, p *fixturePlacement, now func() time.Time) *session.Coordinator {
	t.Helper()
	if err := c.Coordinator.Close(); err != nil {
		t.Fatal(err)
	}
	coordinator, err := session.Open(filepath.Join(filepath.Dir(c.Directory), "sessions"),
		map[string]session.Placement{executorKubernetes: p}, testLimit, session.WithClock(now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	return coordinator
}

// Resume takes a new deadline choice within the executor's cap; the owner's
// own work may have none when the executor sets no cap.
func TestResumeTakesAFreshDeadlineChoice(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	c.MaxDuration = 0
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if !v.Deadline.IsZero() {
		t.Fatalf("an uncapped owner session got a deadline: %v", v.Deadline)
	}
	resumed, err := o.Resume(t.Context(), v.ID, uuid.NewString(), "2h")
	if err != nil {
		t.Fatal(err)
	}
	if until := time.Until(resumed.Deadline); until < time.Hour || until > 2*time.Hour {
		t.Fatalf("resume ignored its deadline choice: %v", resumed.Deadline)
	}

	capped, _ := fixture(t)
	owner := openOwner(t, capped)
	w := startInteractive(t, owner, interactiveRequest())
	if _, err = owner.Stop(t.Context(), w.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for _, choice := range []string{deadline.NoneArg, "2h"} {
		if _, err = owner.Resume(t.Context(), w.ID, uuid.NewString(), choice); code(err) != profile.CodeDenied {
			t.Fatalf("resume beyond the executor's cap %q: %v", choice, err)
		}
	}
	if _, err = owner.Resume(t.Context(), w.ID, uuid.NewString(), "bogus"); code(err) != profile.CodeInvalid {
		t.Fatalf("invalid deadline choice: %v", err)
	}
}

// A pulled or cancelled session never resumes on the executor, and a task
// takes none of the interactive owner actions.
func TestResumeRefusesPulledAndCancelledSessions(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	pulled := startInteractive(t, o, interactiveRequest())
	if _, err := o.Stop(t.Context(), pulled.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	transfer := uuid.NewString()
	if _, err := o.BeginExport(t.Context(), pulled.ID, transfer); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Resume(t.Context(), pulled.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
		t.Fatalf("an exporting session resumed: %v", err)
	}
	if _, err := o.Claim(t.Context(), pulled.ID, transfer, p.meta.SHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Resume(t.Context(), pulled.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
		t.Fatalf("a pulled session resumed: %v", err)
	}
	cancelled := startInteractive(t, o, interactiveRequest())
	if v, err := o.Cancel(t.Context(), cancelled.ID, uuid.NewString()); err != nil || v.Phase != phaseCancelled {
		t.Fatalf("cancel: %+v %v", v, err)
	}
	if _, err := o.Resume(t.Context(), cancelled.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
		t.Fatalf("a cancelled session resumed: %v", err)
	}
	task := submit(t, o)
	waitPhase(t, o, task.ID, phaseRetained)
	if _, err := o.Resume(t.Context(), task.ID, uuid.NewString(), ""); code(err) != profile.CodeUnsupported {
		t.Fatalf("a task resumed as an interactive session: %v", err)
	}
	if _, err := o.Stop(t.Context(), task.ID, uuid.NewString()); code(err) != profile.CodeUnsupported {
		t.Fatalf("a task stopped by its owner: %v", err)
	}
	if _, err := o.Attach(t.Context(), task.ID); code(err) != profile.CodeUnsupported {
		t.Fatalf("a task attached: %v", err)
	}
}

// Only the home principal starts, cancels, stops, resumes or attaches to an
// interactive session. The work token keeps tasks.
func TestWorkTokenCannotUseInteractiveOwnerActions(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	o := openOwner(t, c)
	if _, err := submitRetained(t, o, CallerWorkToken, interactiveRequest()); code(err) != profile.CodeDenied {
		t.Fatalf("the work token started an interactive session: %v", err)
	}
	v := startInteractive(t, o, interactiveRequest())
	if _, err := o.CancelAs(t.Context(), CallerWorkToken, v.ID, uuid.NewString()); code(err) != profile.CodeDenied {
		t.Fatalf("the work token cancelled an interactive session: %v", err)
	}
	token := strings.Repeat("t", 32)
	home := strings.Repeat("h", 32)
	h, err := NewHandler(o, token, homeToken(home))
	if err != nil {
		t.Fatal(err)
	}
	post := func(bearer, action, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/work/"+action, strings.NewReader(body))
		r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	reference := `{"id":"` + v.ID + `","operationId":"` + uuid.NewString() + `"}`
	for _, action := range []string{"stop", "resume", "attach"} {
		if w := post(token, action, reference+"\n"); w.Code != http.StatusForbidden {
			t.Fatalf("the work token reached %s: %d %s", action, w.Code, w.Body.String())
		}
	}
	q, _ := json.Marshal(interactiveRequest())
	if w := post(token, "run", string(q)); w.Code != http.StatusForbidden {
		t.Fatalf("the work token started an interactive session over HTTP: %d %s", w.Code, w.Body.String())
	}
	if w := post(token, "cancel", reference); w.Code != http.StatusForbidden {
		t.Fatalf("the work token cancelled an interactive session over HTTP: %d %s", w.Code, w.Body.String())
	}
	if w := post(home, "stop", reference); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"phase":"retained"`) {
		t.Fatalf("the home principal could not stop its session: %d %s", w.Code, w.Body.String())
	}
	resume := `{"id":"` + v.ID + `","operationId":"` + uuid.NewString() + `","maxDuration":"30s"}`
	if w := post(home, "resume", resume); w.Code != http.StatusOK {
		t.Fatalf("the home principal could not resume its session: %d %s", w.Code, w.Body.String())
	}
}

// attachServer serves the owner API over TLS 1.3, as the executor does, so
// an attachment streams in both directions.
func attachServer(t *testing.T, o *Owner, home string) *httptest.Server {
	t.Helper()
	h, err := NewHandler(o, strings.Repeat("t", 32), homeToken(home))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(h)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func attach(t *testing.T, server *httptest.Server, home, body string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/work/attach", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+home)
	r.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// Attach names a session, never a launch: the executor finds the active
// visit in its own journal and carries the terminal's frames to it.
func TestAttachCarriesTerminalFramesToTheActiveVisit(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	home := strings.Repeat("h", 32)
	server := attachServer(t, o, home)
	frames := `{"op":"resize","rows":24,"columns":80}` + "\n" + `{"op":"write","data":"aGk="}` + "\n"
	status, output := attach(t, server, home, `{"id":"`+v.ID+`"}`+"\n"+frames)
	if status != http.StatusOK || output != frames {
		t.Fatalf("attachment: %d %q", status, output)
	}
	p.mu.Lock()
	attached := p.attached
	p.mu.Unlock()
	if len(attached) != 1 || string(attached[0]) != frames {
		t.Fatalf("the visit received %q", attached)
	}
	launch, err := json.Marshal(session.Launch{ExecutionID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"launch":    `{"id":"` + v.ID + `","launch":` + string(launch) + `}` + "\n",
		"malformed": `{"id":` + "\n",
		"unknown":   `{"id":"` + uuid.NewString() + `"}` + "\n",
	} {
		if status, output := attach(t, server, home, body); status != http.StatusBadRequest {
			t.Fatalf("%s envelope accepted: %d %s", name, status, output)
		}
	}
	status, output = attach(t, server, home, `{"id":"`+v.ID+`"}`+"\n"+`{"op":"configure","data":"aGk="}`+"\n")
	if status != http.StatusOK || !strings.Contains(output, "attachment unavailable") {
		t.Fatalf("a control frame reached the terminal: %d %q", status, output)
	}
	if _, err = o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if status, output = attach(t, server, home, `{"id":"`+v.ID+`"}`+"\n"); status != http.StatusConflict ||
		!strings.Contains(output, `"conflict"`) {
		t.Fatalf("attached to a stopped session: %d %s", status, output)
	}
}

// Attaching to a session whose harness has exited stops it and refuses.
func TestAttachRefusesASessionWhoseHarnessExited(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	p.mu.Lock()
	p.exited = map[string]bool{v.AllocationID: true}
	p.exit = &session.Exit{Code: 3, Cause: harness.NativeExitSelf}
	p.mu.Unlock()
	if _, err := o.Attach(t.Context(), v.ID); code(err) != profile.CodeConflict {
		t.Fatalf("attached to an exited harness: %v", err)
	}
	if got, err := o.Info(t.Context(), v.ID); err != nil || got.Phase != PhaseFailed {
		t.Fatalf("exited session: %+v %v", got, err)
	}
}

// symlinkArchive is a workspace archive whose first entry is a symbolic link
// rather than the manifest.
func symlinkArchive(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Name: "manifest.json", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// An uploaded workspace is validated like a moved checkpoint before anything
// is kept, and the session starts from it.
func TestInteractiveUploadIsValidatedLikeAMovedCheckpoint(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	upload, err := workspace.Capture(t.Context(), c.Repositories[repositorySproozi].Snapshot, nil, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	original, err := workspace.Inspect(upload, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	q := interactiveRequest()
	q.Workspace = upload
	// An upload is kept, not captured, so this session starts as Submit does.
	submitted, err := o.Submit(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if submitted.Mode != ModeInteractive {
		t.Fatalf("submission lost its mode: %+v", submitted)
	}
	v := waitPhase(t, o, submitted.ID, phaseActive)
	p.mu.Lock()
	input := p.inputs[v.AllocationID]
	p.mu.Unlock()
	if restored, err := workspace.Inspect(input, testLimit); err != nil || restored.Revision != original.Revision {
		t.Fatalf("the session did not start from its upload: %+v %v", restored, err)
	}
	if again, err := submitRetained(t, o, CallerHome, q); err != nil || again.ID != v.ID || again.AllocationID != v.AllocationID {
		t.Fatalf("upload replay: %+v %v", again, err)
	}
	for name, change := range map[string]func(*Submit){
		"oversize":  func(q *Submit) { q.Workspace = make([]byte, testLimit+1) },
		"malformed": func(q *Submit) { q.Workspace = []byte("not a workspace archive") },
		"symlink":   func(q *Submit) { q.Workspace = symlinkArchive(t) },
		"truncated": func(q *Submit) { q.Workspace = upload[:len(upload)/2] },
		"task":      func(q *Submit) { q.Mode, q.Task = "", fixtureTask },
		"revision": func(q *Submit) {
			q.WorkspaceFrom = &RevisionSource{SessionID: v.ID, Digest: strings.Repeat("0", 64), Revision: original.Revision}
		},
		"digest": func(q *Submit) { q.WorkspaceDigest = "sha256:" + strings.Repeat("0", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := interactiveRequest()
			bad.Workspace = upload
			change(&bad)
			if _, err := submitRetained(t, o, CallerHome, bad); code(err) != profile.CodeInvalid {
				t.Fatalf("%s upload accepted: %v", name, err)
			}
		})
	}
	byToken := interactiveRequest()
	byToken.Workspace = upload
	if _, err = submitRetained(t, o, CallerWorkToken, byToken); code(err) != profile.CodeDenied {
		t.Fatalf("the work token uploaded a workspace: %v", err)
	}
}

// The run route admits an upload up to the checkpoint limit, and only from
// the home principal; the work token keeps the task's smaller bound.
func TestRunBodyBoundsAnUpload(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	c.MaxCheckpointBytes = 1 << 20
	o := openOwner(t, c)
	token, home := strings.Repeat("t", 32), strings.Repeat("h", 32)
	h, err := NewHandler(o, token, homeToken(home))
	if err != nil {
		t.Fatal(err)
	}
	post := func(bearer string, size int) (int, string) {
		q := interactiveRequest()
		q.Workspace = make([]byte, size)
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/work/run", bytes.NewReader(body))
		r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	// Zero bytes are no archive: within the bound the upload reaches
	// validation; past it the route refuses the body before decoding it.
	if status, body := post(home, 1<<20); status != http.StatusBadRequest || body != `{"error":"invalid_request"}` {
		t.Fatalf("an upload at the limit: %d %s", status, body)
	}
	// One byte over the checkpoint limit still fits the body's slack for
	// the profile and the other fields; the owner refuses it.
	if status, body := post(home, 1<<20+1); status != http.StatusBadRequest || body != `{"error":"invalid_request"}` {
		t.Fatalf("an upload over the limit: %d %s", status, body)
	}
	if status, body := post(home, 1<<20+int(agentprofile.EncodedArchiveBytes)+32<<10); status != http.StatusBadRequest ||
		body != "Input exceeds bound" {
		t.Fatalf("an upload past the body bound: %d %s", status, body)
	}
	if status, body := post(token, 1<<20); status != http.StatusBadRequest || body != "Input exceeds bound" {
		t.Fatalf("the work token's bound admitted an upload: %d %s", status, body)
	}
	if list, err := o.List(t.Context(), SessionQuery{}); err != nil || len(list) != 0 {
		t.Fatalf("a refused upload kept a session: %+v %v", list, err)
	}
}

// The owner client attaches through its transport: the frames it sends reach
// the visit, and the visit's output comes back.
func TestClientAttachesThroughTheOwnerTransport(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	home := strings.Repeat("h", 32)
	server := attachServer(t, o, home)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport, err := profile.Connect(profile.Connection{Origin: server.URL, Token: home, Roots: roots,
		MaxCheckpointBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	client := ClientFor(transport)
	defer func() { _ = client.Close() }()
	frames := `{"op":"write","data":"aGk="}` + "\n"
	output, err := client.Attach(t.Context(), v.ID, strings.NewReader(frames))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(output)
	_ = output.Close()
	if err != nil || string(data) != frames {
		t.Fatalf("attachment: %q %v", data, err)
	}
	if _, err = ClientFor(noTerminal{}).Attach(t.Context(), v.ID, strings.NewReader("")); err == nil {
		t.Fatal("a transport without attachments attached")
	}
}

// noTerminal is an owner transport that cannot attach.
type noTerminal struct{}

func (noTerminal) CallOwner(context.Context, string, any, any) error { return nil }
func (noTerminal) Close()                                            {}

// olderView is a session as v0.3.2 decodes it, refusing any field it doesn't know.
type olderView struct {
	View
	CheckpointInfo *struct {
		Harness   harness.NativeKind `json:"harness"`
		ThreadID  string             `json:"threadId"`
		TurnID    string             `json:"turnId"`
		SHA256    string             `json:"sha256"`
		Bytes     int                `json:"bytes"`
		Workspace workspace.Metadata `json:"workspace"`
	} `json:"checkpointInfo,omitempty"`
	Exit *struct {
		Code     int                     `json:"code"`
		Output   string                  `json:"output,omitempty"`
		Deadline bool                    `json:"deadline,omitempty"`
		Cause    harness.NativeExitCause `json:"cause,omitempty"`
	} `json:"exit,omitempty"`
}

// A session saved in the middle of a turn, or whose work was lost, doesn't cost
// an older client its session list or the answer to its stop: both leave out the
// fields that it refuses, for that client only.
func TestAnswersAreReadableToOlderClients(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	s := interrupted.New(t, harness.NativeCodex, testInstructions)
	data, err := s.Capture(t.Context(), []string{"capture-interrupted", "--thread", interrupted.Thread, "--unended-turn", "*"})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := checkpoint.Inspect(data, testLimit)
	if err != nil || !meta.Interrupted {
		t.Fatalf("checkpoint %+v: %v", meta, err)
	}
	o := openOwner(t, c)
	v := startInteractive(t, o, interactiveRequest())
	p.mu.Lock()
	p.checkpointFor = func(session.Launch) ([]byte, checkpoint.Metadata, string, error) {
		return data, meta, interrupted.Thread, nil
	}
	p.exited = map[string]bool{v.AllocationID: true}
	p.exit = (*session.Exit)(nil).CouldNotSave()
	p.mu.Unlock()
	home := strings.Repeat("h", 32)
	h, err := NewHandler(o, strings.Repeat("t", 32), homeToken(home))
	if err != nil {
		t.Fatal(err)
	}
	ask := func(action, body, known string) []byte {
		r := httptest.NewRequest(http.MethodPost, "/work/"+action, strings.NewReader(body))
		r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		r.Header.Set("Authorization", "Bearer "+home)
		r.Header.Set("Content-Type", "application/json")
		if known != "" {
			r.Header.Set("Sproozi-Known-Fields", known)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	stop := `{"id":"` + v.ID + `","operationId":"` + uuid.NewString() + `"}`
	var stopped olderView
	if err = decode(ask(actionStop, stop, ""), &stopped); err != nil || stopped.ID != v.ID ||
		stopped.Exit == nil || stopped.CheckpointInfo == nil || stopped.CheckpointInfo.SHA256 != meta.SHA256 {
		t.Errorf("stop for an older client: %+v %v", stopped, err)
	}
	var listed []olderView
	if err = decode(ask("list", "{}", ""), &listed); err != nil || len(listed) != 1 || listed[0].ID != v.ID {
		t.Errorf("list for an older client: %+v %v", listed, err)
	}
	var current []View
	if err = decode(ask("list", "{}", "exit.lost,checkpointInfo.interrupted"), &current); err != nil ||
		len(current) != 1 || !current[0].CheckpointInfo.Interrupted || current[0].Exit.Lost != session.LostAll {
		t.Errorf("list for a current client: %+v %v", current, err)
	}
}
