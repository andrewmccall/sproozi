package docker

import (
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/lifecycletest"
)

// The grant's table passes the checks every lifecycle table shares (ADR
// 0058, ADR 0060). Only revoked is terminal. Events that start work are
// refused once the launch deadline has passed; revoking, sealing and binding
// are not. The grant's other deadline check, refusing to authenticate after
// it, records no event.
func TestGrantTransitionTable(t *testing.T) {
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	lifecycletest.Check(t, lifecycletest.Table[grantPhase, grantEvent]{
		Name:     "docker gateway grant",
		States:   grantPhases,
		Initial:  []grantPhase{grantNone},
		Moves:    lifecycletest.Rows(grantTransitions, func(r grantRule) map[grantPhase]grantPhase { return r.to }),
		Terminal: []grantPhase{revoked},
		Deadline: &lifecycletest.Deadline[grantPhase, grantEvent]{
			RefusedAfter: func(ev grantEvent) bool { return grantTransitions[ev].refusedAfterDeadline },
			StartsWork:   []grantEvent{evInitialize, evInitialized, evActivate},
		},
		Apply: func(from grantPhase, ev grantEvent) (grantPhase, error) {
			r := record{Phase: from}
			err := r.apply(ev)
			if err != nil && !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s from %q: refusal does not say so: %v", ev, from, err)
			}
			return r.Phase, err
		},
		Admit: func(from grantPhase, ev grantEvent, when lifecycletest.When) error {
			r := record{Phase: from, Launch: session.Launch{Deadline: at}}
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
