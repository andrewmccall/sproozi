package registry

import (
	"errors"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil/lifecycletest"
)

// The registration's table passes the checks every lifecycle table shares
// (ADR 0058, ADR 0060). Stopped and cancelled are terminal; cancel counts as
// a way out after the deadline, because the session keeps its checkpoint in
// the execution journal, not here. Only create and activate, which start
// work, are refused once the registration's deadline has passed; recording
// an observed outcome, stopping, cancelling and accounting are not. An
// undeclared event is a conflict and an expired one ErrExpired.
func TestRegistrationTransitionTable(t *testing.T) {
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	lifecycletest.Check(t, lifecycletest.Table[Phase, registrationEvent]{
		Name:     "kubernetes session registration",
		States:   phases,
		Initial:  []Phase{phaseNone},
		Moves:    lifecycletest.Rows(registrationTransitions, func(r registrationRule) map[Phase]Phase { return r.to }),
		Terminal: []Phase{Stopped, Cancelled},
		Deadline: &lifecycletest.Deadline[Phase, registrationEvent]{
			RefusedAfter: func(ev registrationEvent) bool { return registrationTransitions[ev].refusedAfterDeadline },
			StartsWork:   []registrationEvent{evCreate, evActivate},
		},
		Apply: func(from Phase, ev registrationEvent) (Phase, error) {
			r := stored{Phase: from}
			err := r.apply(ev)
			if err != nil && !errors.Is(err, ErrConflict) {
				t.Errorf("%s from %q: refusal is not a conflict: %v", ev, from, err)
			}
			return r.Phase, err
		},
		Admit: func(from Phase, ev registrationEvent, when lifecycletest.When) error {
			r := stored{Phase: from, Registration: storedRegistration{Registration: Registration{OriginalDeadline: at}}}
			var err error
			switch when {
			case lifecycletest.Before:
				err = r.admit(ev, at.Add(-time.Second))
			case lifecycletest.Past:
				err = r.admit(ev, at)
			default:
				r.Registration.OriginalDeadline = time.Time{}
				err = r.admit(ev, at.Add(100*365*24*time.Hour))
			}
			if err != nil && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrExpired) {
				t.Errorf("%s from %q %s: refusal is neither a conflict nor expired: %v", ev, from, when, err)
			}
			if err != nil && when == lifecycletest.Past && registrationTransitions[ev].refusedAfterDeadline &&
				!errors.Is(err, ErrExpired) {
				t.Errorf("%s from %q past the deadline: %v, want ErrExpired", ev, from, err)
			}
			return err
		},
	})
}
