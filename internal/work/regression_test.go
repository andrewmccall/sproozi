package work

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// waitDriver waits until no background driver runs for id and returns the
// session's view then.
func waitDriver(t *testing.T, o *Owner, id string) View {
	t.Helper()
	ctx, cancel := untilDeadline(t)
	defer cancel()
	for {
		o.mu.Lock()
		running := o.running[id] != nil
		o.mu.Unlock()
		if !running {
			v, err := o.Info(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		select {
		case <-ctx.Done():
			t.Fatal("driver did not settle")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// waitDrivers waits until no background driver runs. Open and every action
// register the drivers they start before they return, so once none runs,
// nothing the test did can start a step later.
func waitDrivers(t *testing.T, o *Owner) {
	t.Helper()
	if !testutil.Eventually(time.Minute, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return len(o.running) == 0
	}) {
		t.Fatal("a driver did not settle")
	}
}

// A task whose turn outlasts the supervisor's quiesce wait keeps stopping
// until the turn completes; it is never reported as an unknown stop.
func TestTaskLongerThanTheQuiesceWaitKeepsStopping(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	p.turnPending = 2
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	v := submit(t, o)
	ctx, cancel := untilDeadline(t)
	defer cancel()
	for {
		got, err := o.Info(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(string(got.Phase), "unknown") {
			t.Fatalf("a turn still running was reported as %s: %s", got.Phase, got.Problem)
		}
		if got.Phase == phaseRetained {
			if got.Result != testResult {
				t.Fatalf("retained without its result: %+v", got)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("task stayed %s: %s", got.Phase, got.Problem)
		case <-time.After(time.Millisecond):
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stops != 3 || p.active != 1 {
		t.Fatalf("stops=%d activations=%d, want 3 and 1", p.stops, p.active)
	}
}

// An unstarted task whose deadline passed is cancelled with that problem, and
// recovering it does not start it again.
func TestExpiredUnstartedTaskIsCancelled(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.MaxDuration = 0
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	v, err := o.Submit(t.Context(), Submit{RequestID: uuid.NewString(), Repository: repositorySproozi,
		Harness: harness.NativeCodex, Executor: executorKubernetes, Task: fixtureTask, MaxDuration: "1ns"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got := waitDriver(t, o, v.ID)
		if got.Phase != phaseCancelled || !strings.Contains(got.Problem, "deadline") {
			t.Fatalf("expired task is %s: %q", got.Phase, got.Problem)
		}
		if _, err = o.Recover(t.Context(), v.ID); err != nil {
			t.Fatal(err)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.initial != 0 || p.active != 0 {
		t.Fatalf("expired task started: prepared=%d activated=%d", p.initial, p.active)
	}
}

// A task whose deadline passes while the driver is already recovering its
// start, so the coordinator ends that start, follows the rule for a task whose
// deadline passed before it started: it is cancelled with that problem, not
// failed (ADR 0057, ADR 0060). That holds whether nothing was prepared, or a
// prepared incarnation was aborted on the way out: its visit keeps its sealed
// usage, and the cancellation keeps that deduction.
func TestTaskOvertakenInsideRecoveryIsCancelled(t *testing.T) {
	t.Parallel()
	for name, aborted := range map[string]bool{"nothing prepared": false, "prepared then aborted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			taskOvertakenInsideRecovery(t, aborted)
		})
	}
}

func taskOvertakenInsideRecovery(t *testing.T, aborted bool) {
	t.Helper()
	c, p := fixture(t)
	var late atomic.Bool
	coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"),
		map[string]session.Placement{executorKubernetes: p}, testLimit, session.WithClock(func() time.Time {
			if late.Load() {
				return time.Now().Add(time.Hour)
			}
			return time.Now()
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	c.Coordinator = coordinator
	p.mu.Lock()
	if aborted {
		p.lostInitial = true
	} else {
		p.refusePrepare = errors.New("node unavailable")
	}
	p.mu.Unlock()
	o := openOwner(t, c)
	v := submit(t, o)
	if got := waitDriver(t, o, v.ID); got.Phase != phasePreparing {
		t.Fatalf("task whose preparation failed: %s %q", got.Phase, got.Problem)
	}
	p.mu.Lock()
	p.refusePrepare = nil
	p.mu.Unlock()
	// The deadline passes on the coordinator's clock, not yet on the driver's.
	late.Store(true)
	if _, err = o.Recover(t.Context(), v.ID); err != nil {
		t.Fatal(err)
	}
	got := waitDriver(t, o, v.ID)
	if got.Phase != phaseCancelled || got.Problem != problemExpired {
		t.Fatalf("task overtaken inside recovery: %s %q", got.Phase, got.Problem)
	}
	rec, err := coordinator.Inspect(got.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	units := c.Allowances[fixtureModel].Units.Value
	if aborted {
		units -= 7
	}
	if (len(rec.Visits) == 1) != aborted || rec.Remaining[fixtureModel].Units.Value != units || rec.Checkpoint.Path != "" {
		t.Fatalf("cancelled task: %d visits, %d units left, want %d", len(rec.Visits),
			rec.Remaining[fixtureModel].Units.Value, units)
	}
}

// A cancellation that arrives once the task's stop has succeeded never
// discards the retained result: the session stays retained and the
// cancellation is refused.
func TestCancelNeverDiscardsARetainedResult(t *testing.T) {
	t.Parallel()
	for range 3 {
		c, p := fixture(t)
		returning := make(chan struct{})
		p.stopReturning = returning
		o, err := Open(c)
		if err != nil {
			t.Fatal(err)
		}
		v := submit(t, o)
		ctx, cancel := untilDeadline(t)
		select {
		case <-returning:
		case <-ctx.Done():
			t.Fatal("task never stopped")
		}
		cancel()
		_, cancelErr := o.Cancel(t.Context(), v.ID, uuid.NewString())
		got := waitDriver(t, o, v.ID)
		if got.Phase != phaseRetained || got.Result != testResult || got.CheckpointDigest == "" {
			t.Fatalf("cancel after a completed stop left %s: %+v", got.Phase, got)
		}
		if OutcomeCode(cancelErr) != profile.CodeConflict {
			t.Fatalf("cancel of retained work: %v, want conflict", cancelErr)
		}
		if err = o.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
