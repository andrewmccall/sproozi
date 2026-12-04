package main

import (
	"errors"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil/lifecycletest"
)

// The supervisor's table passes the checks every lifecycle table shares
// (ADR 0058, ADR 0060). Serve starts the supervisor unconfigured or
// prepared, and ended is the only terminal phase. Only configure and
// activate, which start work, are refused after the deadline. The deadline
// event is not a way out, so every phase ends without it, and a supervisor
// with no deadline ends too. A refused change leaves the whole lifecycle,
// not only its phase, unchanged.
func TestLifecycleTable(t *testing.T) {
	lifecycletest.Check(t, lifecycletest.Table[phase, event]{
		Name:     "supervisor",
		States:   phases,
		Initial:  []phase{phaseUnconfigured, phasePrepared},
		Moves:    lifecycletest.Rows(transitions, func(r rule) map[phase]phase { return r.to }),
		Terminal: []phase{phaseEnded},
		Deadline: &lifecycletest.Deadline[phase, event]{
			RefusedAfter: func(e event) bool { return transitions[e].refusedAfterDeadline },
			StartsWork:   []event{evConfigure, evActivate},
			NotAnExit:    func(_ phase, e event) bool { return e == evDeadline },
		},
		Apply: func(from phase, e event) (phase, error) {
			l := lifecycle{phase: from, gatedAt: time.Unix(1, 0)}
			before := l
			if !l.apply(change{event: e, at: time.Now()}) {
				if l != before {
					t.Errorf("refused %s in %s changed the lifecycle: %+v", e, from, l)
				}
				return l.phase, errUndeclared
			}
			return l.phase, nil
		},
		Admit: func(from phase, e event, when lifecycletest.When) error {
			err := lifecycle{phase: from}.admit(e, when == lifecycletest.Past)
			if err != nil && !errors.Is(err, errUndeclared) && !errors.Is(err, errPastDeadline) {
				t.Errorf("%s in %s %s: unexpected refusal %v", e, from, when, err)
			}
			return err
		},
	})
}

// The cause is decided once, by the event that forces or settles the end,
// and the supervisor never exits 0 after a forced stop.
func TestCauseIsDecidedOnce(t *testing.T) {
	killed := nativepty.Exit{Code: -1, Reason: nativepty.ForcedStop}
	crashed := nativepty.Exit{Code: 3, Reason: nativepty.NativeExit}
	for _, tc := range []struct {
		name   string
		from   phase
		events []change
		cause  exitCause
		codes  [2]int
	}{
		{"own exit", phaseActive, []change{{event: evExited, exit: nativepty.Exit{Code: 3}}}, causeSelf, [2]int{3, 3}},
		{"own exit, group stop unconfirmed", phaseGated,
			[]change{{event: evExited, err: errors.New("unconfirmed")}}, causeSelf, [2]int{0, 1}},
		{"SIGTERM", phaseActive, []change{{event: evTerminate}, {event: evExited, exit: killed}},
			causeTerminated, [2]int{-1, -1}},
		{"deadline before launch", phasePrepared, []change{{event: evDeadline}, {event: evExited}},
			causeDeadline, [2]int{0, 1}},
		{"graceful", phaseGated, []change{{event: evFinish}, {event: evFinished, exit: killed}},
			causeQuiesced, [2]int{-1, 0}},
		{"terminated while finishing", phaseFinishing,
			[]change{{event: evTerminate}, {event: evExited, exit: killed}, {event: evFinished, exit: killed}},
			causeTerminated, [2]int{-1, -1}},
		{"graceful end before the forced stop's", phaseFinishing,
			[]change{{event: evDeadline}, {event: evFinished, exit: killed}, {event: evExited, exit: killed}},
			causeDeadline, [2]int{-1, -1}},
		{"clean quit as a SIGTERM lands", phaseFinishing,
			[]change{{event: evTerminate}, {event: evFinished, exit: nativepty.Exit{Reason: nativepty.NativeExit}}},
			causeTerminated, [2]int{0, 1}},
		{"fail after a terminate", phaseFinishing, []change{{event: evTerminate}, {event: evFail}},
			causeTerminated, [2]int{0, 0}},
		{"exit while finishing", phaseFinishing,
			[]change{{event: evExited, exit: crashed}, {event: evFinished, exit: crashed, code: 3}},
			causeQuiesced, [2]int{3, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := lifecycle{phase: tc.from}
			for _, c := range tc.events {
				if !l.apply(c) {
					t.Fatalf("%s refused in %s", c.event, l.phase)
				}
			}
			if l.cause != tc.cause || [2]int{l.harnessCode, l.exitCode} != tc.codes {
				t.Fatalf("cause %d codes %d %d, want %d %v", l.cause, l.harnessCode, l.exitCode, tc.cause, tc.codes)
			}
		})
	}
}

// Status reports the control protocol's states: a gated or finishing
// supervisor is stopping, a forcing or ended one stopped.
func TestPhasesReportTheProtocolStates(t *testing.T) {
	want := map[phase]harness.NativeState{
		phaseUnconfigured: harness.NativeUnconfigured, phasePrepared: harness.NativePrepared,
		phaseActive: harness.NativeActive, phaseGated: harness.NativeStopping, phaseFinishing: harness.NativeStopping,
		phaseForcing: harness.NativeStopped, phaseEnded: harness.NativeStopped,
	}
	for _, p := range phases {
		if p.wire() != want[p] {
			t.Errorf("%s reports %s, want %s", p, p.wire(), want[p])
		}
	}
}
