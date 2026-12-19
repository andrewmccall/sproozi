package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/lifecycletest"
	"github.com/google/uuid"
)

// writeRaw stores a record without save's validation, as a damaged or older
// file on disk would be.
func writeRaw(t *testing.T, p *Placement, r placementRecord) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.write(operationKey(r.Launch)+".json", data); err != nil {
		t.Fatal(err)
	}
}

func fixtureReceipt(r placementRecord, i session.Incarnation) *session.Receipt {
	return &session.Receipt{Launch: r.Launch, Incarnation: i, Usage: map[string]budget.TrustedUsage{modelFixtureCapability: {Units: 1, CostMicros: 1}}}
}

// A record whose phase or flags contradict each other is refused on read and
// on write, like the Kubernetes registration's TestCorruptRegistryFailsClosed.
func TestCorruptPlacementRecordFailsClosed(t *testing.T) {
	t.Parallel()
	p, _, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	valid, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("d", 64)
	cases := map[string]func(r *placementRecord){
		"unknown phase":                    func(r *placementRecord) { r.Phase = "paused" },
		"prepared without its agent":       func(r *placementRecord) { r.Phase, r.Agent = phasePrepared, nil },
		"active without its volume":        func(r *placementRecord) { r.Volume = nil },
		"active marked stopped":            func(r *placementRecord) { r.ActualStopped = true },
		"active marked quiet":              func(r *placementRecord) { r.NativeQuiet = true },
		"active naming another thread":     func(r *placementRecord) { r.Thread = uuid.NewString() },
		"active with an exit":              func(r *placementRecord) { r.Exited = &session.Exit{Code: 1} },
		"active with a receipt":            func(r *placementRecord) { r.Receipt = fixtureReceipt(*r, i) },
		"active marked removing":           func(r *placementRecord) { r.Removing = true },
		"stopped without an actual stop":   func(r *placementRecord) { r.Phase, r.Receipt = phaseStopped, fixtureReceipt(*r, i) },
		"stopped without a receipt":        func(r *placementRecord) { r.Phase, r.ActualStopped = phaseStopped, true },
		"aborted without an actual stop":   func(r *placementRecord) { r.Phase = phaseAborted },
		"removed without removing":         func(r *placementRecord) { r.Phase, r.ActualStopped, r.Removed = phaseAborted, true, true },
		"removing an aborted unsealed run": func(r *placementRecord) { r.Phase, r.ActualStopped, r.Removing = phaseAborted, true, true },
		"receipt for another incarnation": func(r *placementRecord) {
			r.Phase, r.ActualStopped, r.Receipt = phaseStopping, true, fixtureReceipt(*r, session.Incarnation{ExecutionID: i.ExecutionID, ResourceUID: strings.Repeat("e", 64)})
		},
		"receipt before the actual stop": func(r *placementRecord) { r.Phase, r.Receipt = phaseStopping, fixtureReceipt(*r, i) },
		"checkpoint without a receipt":   func(r *placementRecord) { r.Phase, r.ActualStopped, r.CheckpointDigest = phaseStopping, true, digest },
		"malformed checkpoint digest": func(r *placementRecord) {
			r.Phase, r.ActualStopped, r.Receipt, r.CheckpointDigest = phaseStopping, true, fixtureReceipt(*r, i), "not-a-digest"
		},
		"turnless resumed visit":  func(r *placementRecord) { r.Phase, r.NativeQuiet, r.Turnless = phaseStopping, true, true },
		"bound thread not a UUID": func(r *placementRecord) { r.Phase, r.Thread = phaseStopping, "../elsewhere" },
		"turnless and exited": func(r *placementRecord) {
			r.Phase, r.NativeQuiet, r.Turnless, r.Exited = phaseStopping, true, true, &session.Exit{Code: 1}
		},
		"cancelled preparation with a receipt": func(r *placementRecord) {
			r.Phase, r.ActualStopped, r.Receipt = phasePreparationAborting, true, fixtureReceipt(*r, i)
		},
		"cancelled preparation marked quiet": func(r *placementRecord) { r.Phase, r.NativeQuiet = phasePreparationAborting, true },
	}
	for name, corrupt := range cases {
		r := valid
		corrupt(&r)
		if err := p.save(r); err == nil {
			t.Errorf("%s: save accepted the record", name)
		}
		writeRaw(t, p, r)
		if _, err := p.load(l); err == nil {
			t.Errorf("%s: load accepted the record", name)
		}
		if _, err := p.Inspect(t.Context(), l); err == nil {
			t.Errorf("%s: inspect accepted the record", name)
		}
		writeRaw(t, p, valid)
	}
	if _, err := p.load(l); err != nil {
		t.Fatalf("restored record refused: %v", err)
	}
}

// Every operation refuses a phase its transition table leaves out, and the
// refusal changes neither the record nor the grant.
func TestPlacementOperationsRefusedOutsideTheirPhases(t *testing.T) {
	t.Parallel()
	type op func(p *Placement, l session.Launch, i session.Incarnation) error
	stop := func(p *Placement, l session.Launch, i session.Incarnation) error {
		_, err := p.Stop(t.Context(), l, i)
		return err
	}
	abort := func(p *Placement, l session.Launch, i session.Incarnation) error {
		_, err := p.Abort(t.Context(), l, i)
		return err
	}
	activate := func(p *Placement, l session.Launch, i session.Incarnation) error {
		return p.Activate(t.Context(), l, i)
	}
	prepare := func(p *Placement, l session.Launch, _ session.Incarnation) error {
		_, err := p.Prepare(t.Context(), l, fixtureArtifact(t))
		return err
	}
	cases := []struct {
		from dockerPhase
		name placementEvent
		op   op
	}{
		{phaseCreating, evStop, stop},
		{phaseAborting, evStop, stop},
		{phaseAborted, evStop, stop},
		{phasePreparationAborting, evStop, stop},
		{phaseCreating, evAbort, abort},
		{phasePreparationAborting, evAbort, abort},
		{phaseCreating, evActivate, activate},
		{phaseStopping, evActivate, activate},
		{phaseStopped, evActivate, activate},
		{phaseAborting, evActivate, activate},
		{phaseAborted, evActivate, activate},
		{phasePreparationAborting, evActivate, activate},
		{phaseActivating, evPrepared, prepare},
		{phaseActive, evPrepared, prepare},
		{phaseStopping, evPrepared, prepare},
		{phaseAborted, evPrepared, prepare},
	}
	for _, c := range cases {
		t.Run(string(c.from)+"/"+string(c.name), func(t *testing.T) {
			t.Parallel()
			p, f, a, l, i := activeFixture(t, testutil.PrivateDir(t))
			r, err := p.load(l)
			if err != nil {
				t.Fatal(err)
			}
			r.Phase = c.from
			if c.from == phaseStopped || c.from == phaseAborted {
				if err = p.engine.Stop(t.Context(), *r.Agent); err != nil {
					t.Fatal(err)
				}
				r.ActualStopped, r.Receipt = true, fixtureReceipt(r, i)
				// Keep the containers so the refusal, not a removal, is observed.
				f.failRemove = true
			}
			if err = p.save(r); err != nil {
				t.Fatalf("fixture record invalid: %v", err)
			}
			a.revoked = false
			if err = c.op(p, l, i); err == nil {
				t.Fatalf("%s accepted from %s", c.name, c.from)
			}
			after, err := p.load(l)
			if err != nil || after.Phase != c.from {
				t.Fatalf("refused %s changed the record: %s %v", c.name, after.Phase, err)
			}
			if a.revoked {
				t.Fatalf("refused %s revoked the grant", c.name)
			}
		})
	}
}

// A preparation cancelled after its grant was initialized revokes the grant,
// so every grant record ends revoked.
func TestCancelledPreparationRevokesItsGrant(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	config := fixtureConfig()
	config.ProfileDirectory = filepath.Join(testutil.PrivateDir(t), "profile")
	// A reserved skill name fails preparation after the grant is initialized.
	writeProfileFixture(t, config.ProfileDirectory, "sproozi-access", "Profile instructions")
	a := &fakeAuthority{engine: f}
	p := openFixtureWith(t, testutil.PrivateDir(t), f, a, config)
	if _, err := p.Prepare(t.Context(), l, data); err == nil {
		t.Fatal("expected failed preparation")
	}
	if a.init != 1 {
		t.Fatalf("fixture did not initialize the grant: %d", a.init)
	}
	a.revokeErr = errors.New("registry unavailable")
	if err := p.AbortPreparation(t.Context(), l); err == nil {
		t.Fatal("cancellation finished without revoking the grant")
	}
	if r, err := p.load(l); err != nil || r.ActualStopped || r.Removing {
		t.Fatalf("unrevoked grant was recorded as stopped: %+v %v", r, err)
	}
	a.revokeErr = nil
	if err := p.AbortPreparation(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	if !a.revoked || a.activate != 0 || a.seals != 0 {
		t.Fatalf("grant after cancelled preparation: revoked=%v activate=%d seals=%d", a.revoked, a.activate, a.seals)
	}
	assertReleasedPreparation(t, p, f, l)
}

// The placement record's table passes the checks every lifecycle table
// shares (ADR 0058, ADR 0060). Stopped, aborted and preparation-aborting are
// terminal: their release is a sub-state, not a phase. Only events that start
// or extend work are refused after the launch's deadline; recording an
// activation that happened is not.
func TestPlacementTransitionTable(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	lifecycletest.Check(t, lifecycletest.Table[dockerPhase, placementEvent]{
		Name:     "docker placement",
		States:   dockerPhases,
		Initial:  []dockerPhase{phaseNone},
		Moves:    lifecycletest.Rows(placementTransitions, func(r placementRule) map[dockerPhase]dockerPhase { return r.to }),
		Terminal: []dockerPhase{phaseStopped, phaseAborted, phasePreparationAborting},
		Deadline: &lifecycletest.Deadline[dockerPhase, placementEvent]{
			RefusedAfter: func(ev placementEvent) bool { return placementTransitions[ev].refusedAfterDeadline },
			StartsWork:   []placementEvent{evCreate, evPrepared, evActivate, evAttach},
		},
		Apply: func(from dockerPhase, ev placementEvent) (dockerPhase, error) {
			r := placementRecord{Phase: from}
			err := r.apply(ev)
			if err != nil && !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s from %q: refusal does not say so: %v", ev, from, err)
			}
			return r.Phase, err
		},
		Admit: func(from dockerPhase, ev placementEvent, when lifecycletest.When) error {
			r := placementRecord{Phase: from, Launch: session.Launch{Deadline: at}}
			switch when {
			case lifecycletest.Before:
				return r.admit(ev, at.Add(-time.Second))
			case lifecycletest.Past:
				return r.admit(ev, at)
			}
			r.Launch.Deadline = time.Time{}
			return r.admit(ev, at.Add(100*365*24*time.Hour))
		},
	})
}

// A preparation that never completed is cancelled after its deadline: the
// creating record's only exit, abort-preparation, is applied without admit,
// so the table test cannot see a deadline check written into AbortPreparation
// itself. The execution journal's abandon and cancel both end through it.
func TestAbortPreparationOfCreatingRecordAfterDeadline(t *testing.T) {
	t.Parallel()
	f := newFakeDocker()
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	original := p.engine.execute
	p.engine.execute = func(ctx context.Context, input []byte, max int, args []string) ([]byte, error) {
		if args[0] == createCommand && strings.HasSuffix(args[2], "-"+roleAgent) {
			return nil, errors.New("agent image unavailable")
		}
		return original(ctx, input, max, args)
	}
	l := fixtureLaunch(t, fixtureArtifact(t))
	l.ThreadID, l.CheckpointDigest = "", ""
	if _, err := p.Prepare(t.Context(), l, []byte("workspace-continuity")); err == nil {
		t.Fatal("expected failed preparation")
	}
	if r, err := p.load(l); err != nil || r.Phase != phaseCreating {
		t.Fatalf("fixture record: %+v %v", r, err)
	}
	p.now = func() time.Time { return l.Deadline.Add(time.Hour) }
	if err := p.AbortPreparation(t.Context(), l); err != nil {
		t.Fatalf("abort-preparation after the deadline: %v", err)
	}
	assertReleasedPreparation(t, p, f, l)
}

// Preparing a visit already prepared replays its incarnation after the
// deadline, while a new visit is refused (ADR 0058).
func TestPrepareReplayAfterDeadline(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return l.Deadline.Add(time.Hour) }
	if again, err := p.Prepare(t.Context(), l, data); err != nil || again != i {
		t.Fatalf("prepare replay after the deadline: %+v %v", again, err)
	}
	fresh := fixtureLaunch(t, data)
	fresh.Deadline = l.Deadline
	if _, err = p.Prepare(t.Context(), fresh, data); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("new visit after its deadline: %v", err)
	}
	if _, err = p.load(fresh); !os.IsNotExist(err) {
		t.Fatalf("refused visit retained a record: %v", err)
	}
}

// An Activate replay of an active visit answers from the record and no longer
// re-verifies the containers, so it succeeds after they are gone; the next
// Inspect, which still verifies them, reports the loss.
func TestActivateReplayDoesNotReverifyAndInspectReportsTheLoss(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := activeFixture(t, testutil.PrivateDir(t))
	activations := a.activate
	clear(f.containers)
	if err := p.Activate(t.Context(), l, i); err != nil {
		t.Fatalf("activation replay: %v", err)
	}
	if a.activate != activations {
		t.Fatal("activation replay repeated the grant activation")
	}
	if o, err := p.Inspect(t.Context(), l); err == nil {
		t.Fatalf("inspect accepted a visit whose containers are gone: %+v", o)
	}
}

// Activating a visit already recorded active replays the recorded outcome: it
// is not refused once the deadline has passed (ADR 0058), and a replay whose
// side effects would now fail leaves the visit active.
func TestActivateReplayOfAnActiveVisit(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(p *Placement, f *fakeDocker, l session.Launch){
		"after the deadline": func(p *Placement, _ *fakeDocker, l session.Launch) {
			p.now = func() time.Time { return l.Deadline.Add(time.Hour) }
		},
		"native activation now refused": func(_ *Placement, f *fakeDocker, _ session.Launch) { f.rejectNativeActivation = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
			set(p, f, l)
			replayErr := p.Activate(t.Context(), l, i)
			r, err := p.load(l)
			if replayErr != nil || err != nil || r.Phase != phaseActive {
				t.Fatalf("activation replay: %v; phase now %s %v", replayErr, r.Phase, err)
			}
		})
	}
}
