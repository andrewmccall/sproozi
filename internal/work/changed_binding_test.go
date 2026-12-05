package work

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
)

// bindingChanges are the executor's fixed bindings an administrator may
// change while its catalogue keeps sessions started under the old ones,
// each named as a session's problem names it. A new placement name comes
// with a coordinator that knows the placement under that name alone, as
// the executor opens it.
var bindingChanges = []struct {
	name   string
	change func(*testing.T, *Config, *fixturePlacement)
}{
	{bindingInstructions, func(_ *testing.T, c *Config, _ *fixturePlacement) {
		c.InstructionDigest = hash([]byte("new approved instructions"))
	}},
	{bindingTemplate, func(_ *testing.T, c *Config, _ *fixturePlacement) {
		c.TemplateName = "portable-codex-next"
		for id, d := range c.Projects {
			d.Template = c.TemplateName
			c.Projects[id] = d
		}
	}},
	{bindingPlacement, func(t *testing.T, c *Config, p *fixturePlacement) {
		c.Placement = "kubernetes-next"
		reopenUnderPlacement(t, c, p)
	}},
	{bindingHarness, func(_ *testing.T, c *Config, _ *fixturePlacement) { c.Harness = harness.NativeClaude }},
}

// reopenUnderPlacement opens c's coordinator again with p as its only
// placement, under c's placement name.
func reopenUnderPlacement(t *testing.T, c *Config, p *fixturePlacement) {
	t.Helper()
	if err := c.Coordinator.Close(); err != nil {
		t.Fatal(err)
	}
	coordinator, err := session.Open(filepath.Join(filepath.Dir(c.Directory), "sessions"),
		map[string]session.Placement{c.Placement: p}, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	c.Coordinator = coordinator
}

// An administrator may change the executor's instructions (and so its
// instructionDigest, as the example runtime says to), its template, its
// placement name or its harness while the catalogue keeps sessions started
// under the old ones. The executor still starts, and those sessions are
// listed, pulled and removed, and new work may start from their revisions
// under the new binding; a resume, which would continue one under the new
// binding, is refused, and the session's problem says what to do (ADR 0087).
func TestRetainedSessionsOutliveAChangedExecutorBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range bindingChanges {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, p := projectFixture(t)
			o, err := Open(c)
			if err != nil {
				t.Fatal(err)
			}
			pulled := submit(t, o)
			removed := submit(t, o)
			stopped := startInteractive(t, o, interactiveRequest())
			if _, err = o.Stop(t.Context(), stopped.ID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			waitPhase(t, o, pulled.ID, phaseRetained)
			source := waitPhase(t, o, removed.ID, phaseRetained)
			if err = o.Close(); err != nil {
				t.Fatal(err)
			}
			tc.change(t, &c, p)
			o, err = Open(c)
			if err != nil {
				t.Fatalf("executor with a changed %s cannot open its catalogue: %v", tc.name, err)
			}
			defer func() { _ = o.Close() }()
			listed, err := o.List(t.Context(), SessionQuery{})
			if err != nil || len(listed) != 3 {
				t.Fatalf("list after the change: %v %v", listed, err)
			}
			want := "the executor's " + tc.name + " changed since this session started, so it starts no more work; pull or remove it"
			for _, v := range listed {
				if v.Phase != phaseRetained || v.Problem != want {
					t.Fatalf("session %s after the change: phase %s, problem %q, want %q", v.ID, v.Phase, v.Problem, want)
				}
			}
			if _, err = o.Resume(t.Context(), stopped.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
				t.Fatalf("resume under a changed %s: %v", tc.name, err)
			}

			// New work starts from an old session's revision, under the new
			// binding.
			q := Submit{RequestID: uuid.NewString(), Repository: repositorySproozi, Harness: c.Harness,
				Executor: c.Placement, Task: fixtureTask, WorkspaceFrom: &RevisionSource{SessionID: source.ID,
					Digest: source.CheckpointDigest, Revision: source.CheckpointInfo.Workspace.Revision}}
			fresh, err := o.Submit(t.Context(), q)
			if err != nil {
				t.Fatalf("new work from a session of the old %s: %v", tc.name, err)
			}
			r, err := o.read(fresh.ID)
			if err != nil || r.First.Harness != c.Harness || r.First.Placement != c.Placement ||
				r.First.InstructionDigest != c.InstructionDigest || r.Association.Template != c.TemplateName {
				t.Fatalf("new work from an old session is not bound to the executor's binding: %+v %+v %v", r.First, r.Association, err)
			}
			if tc.name != bindingHarness {
				// The fixture's checkpoint is a Codex one.
				if done := waitPhase(t, o, fresh.ID, phaseRetained); done.Problem != "" {
					t.Fatalf("new work under the new binding has a problem: %s", done.Problem)
				}
			}

			op := uuid.NewString()
			if _, err = o.BeginExport(t.Context(), pulled.ID, op); err != nil {
				t.Fatalf("begin a pull after the change: %v", err)
			}
			if _, err = o.Claim(t.Context(), pulled.ID, op, source.CheckpointDigest); err != nil {
				t.Fatalf("claim a pull after the change: %v", err)
			}
			if tc.name == bindingHarness {
				// Its dependant never starts; cancel it, so the source is
				// removable.
				if _, err = o.Cancel(t.Context(), fresh.ID, uuid.NewString()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = o.Remove(t.Context(), removed.ID, false); err != nil {
				t.Fatalf("remove after the change: %v", err)
			}
		})
	}
}

// The check of a source that new work starts from is the source's own: its
// export must hold for the launch it stopped under, so a source cannot pass
// as one made under the executor's new instructions.
func TestASourceOfTheOldInstructionsIsCheckedAgainstThem(t *testing.T) {
	t.Parallel()
	c, _ := fixture(t)
	o := openOwner(t, c)
	v := submit(t, o)
	waitPhase(t, o, v.ID, phaseRetained)
	r, err := o.read(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := o.execution(r)
	if err != nil {
		t.Fatal(err)
	}
	stopped, data, err := o.stoppedVisit(rec)
	if err != nil {
		t.Fatal(err)
	}
	e := Export{ID: v.ID, Harness: r.First.Harness, Stopped: stopped, Checkpoint: data}
	if err = ValidateExport(e, c.MaxCheckpointBytes); err != nil {
		t.Fatalf("the source as it stopped: %v", err)
	}
	other := hash([]byte("new approved instructions"))
	receipt := *e.Stopped.Receipt
	e.Stopped.Launch.InstructionDigest, receipt.Launch.InstructionDigest = other, other
	e.Stopped.Receipt = &receipt
	if err = ValidateExport(e, c.MaxCheckpointBytes); err == nil {
		t.Fatal("a source of the old instructions passed as one of the new")
	}
}

// After a changed binding, a session that has not finished starting starts
// nothing more, and an attach or resume is refused. Its problem says how it
// ends: with cancel when the coordinator never received it, and with stop
// or cancel after an instructions change, whose ends the placement still
// carries out. After another placement name the coordinator has no
// placement for its visit, so its ends fail until the previous name is
// restored. (A changed template or harness fails the same way in the
// Kubernetes placement, which the fixture's placement does not imitate; see
// placement's TestEndsOfAnActiveVisitAfterTheExecutorsBindingChanged.)
func TestUnsettledSessionsAfterAChangedExecutorBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range bindingChanges {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, p := projectFixture(t)
			o, err := Open(c)
			if err != nil {
				t.Fatal(err)
			}
			active := startInteractive(t, o, interactiveRequest())
			cancelled := startInteractive(t, o, interactiveRequest())
			// Its driver is held until the owner closes, so the coordinator
			// never receives it.
			q := Submit{RequestID: uuid.NewString(), Repository: repositorySproozi, Harness: harness.NativeCodex,
				Executor: executorKubernetes, Task: fixtureTask}
			o.mu.Lock()
			o.running[o.sessionID(q.RequestID)] = &driver{stop: func() {}, wake: make(chan struct{}, 1)}
			o.mu.Unlock()
			unstarted, err := o.Submit(t.Context(), q)
			if err != nil {
				t.Fatal(err)
			}
			if err = o.Close(); err != nil {
				t.Fatal(err)
			}
			original := c
			tc.change(t, &c, p)
			o = openOwner(t, c)

			problem := "the executor's " + tc.name + " changed since this session started, so it starts no more work; "
			v, err := o.Info(t.Context(), unstarted.ID)
			if err != nil || v.Phase != phasePreparing || v.Problem != problem+"cancel it" {
				t.Fatalf("an unstarted session after the change: %+v %v", v, err)
			}
			if v, err = o.Cancel(t.Context(), unstarted.ID, uuid.NewString()); err != nil || v.Phase != phaseCancelled {
				t.Fatalf("cancel of an unstarted session after the change: %+v %v", v, err)
			}
			p.mu.Lock()
			prepared := p.initial
			p.mu.Unlock()
			if prepared != 2 {
				t.Fatalf("the changed binding prepared %d first visits, want the 2 from before", prepared)
			}

			end := "stop or cancel it"
			if tc.name != bindingInstructions {
				end = "to end it, restore the previous " + tc.name + ", end the session, then change it again"
			}
			if v, err = o.Info(t.Context(), active.ID); err != nil || v.Phase != phaseActive || v.Problem != problem+end {
				t.Fatalf("an active session after the change: %+v %v", v, err)
			}
			if _, err = o.Attach(t.Context(), active.ID); code(err) != profile.CodeConflict {
				t.Fatalf("attach after the change: %v", err)
			}
			if _, err = o.Resume(t.Context(), active.ID, uuid.NewString(), ""); code(err) != profile.CodeConflict {
				t.Fatalf("resume after the change: %v", err)
			}
			if tc.name == bindingPlacement || tc.name == bindingInstructions {
				checkEndsAfterTheChange(t, o, tc.name, active.ID, cancelled.ID, original, c, p)
			}
		})
	}
}

// checkEndsAfterTheChange stops active and cancels cancelled under changed
// binding c: an instructions change ends both. Without the placement they
// started under, neither ends until original's placement name is restored.
func checkEndsAfterTheChange(t *testing.T, o *Owner, name, active, cancelled string, original, c Config, p *fixturePlacement) {
	t.Helper()
	stop, stopErr := o.Stop(t.Context(), active, uuid.NewString())
	cancel, cancelErr := o.Cancel(t.Context(), cancelled, uuid.NewString())
	if name == bindingInstructions {
		if stopErr != nil || stop.Phase != phaseRetained || cancelErr != nil || cancel.Phase != phaseCancelled {
			t.Fatalf("ends after the change: stop %s %v, cancel %s %v", stop.Phase, stopErr, cancel.Phase, cancelErr)
		}
		return
	}
	if stopErr == nil || cancelErr == nil || !strings.Contains(stopErr.Error(), "placement unavailable") ||
		!strings.Contains(cancelErr.Error(), "placement unavailable") {
		t.Fatalf("ends without the session's placement: stop %v, cancel %v", stopErr, cancelErr)
	}
	// The exit the problem names: restore the previous name, end the
	// session, and the change can be made again.
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	restored := original
	restored.Coordinator = c.Coordinator
	reopenUnderPlacement(t, &restored, p)
	o = openOwner(t, restored)
	stop, err := o.Stop(t.Context(), active, uuid.NewString())
	if err != nil || stop.Phase != phaseRetained {
		t.Fatalf("stop after restoring the placement name: %+v %v", stop, err)
	}
	if cancel, err = o.Recover(t.Context(), cancelled); err != nil || cancel.Phase != phaseCancelled {
		t.Fatalf("recover of the cancellation after restoring the placement name: %+v %v", cancel, err)
	}
}
