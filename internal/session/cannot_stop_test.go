package session

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

// A stop its placement can tell it could not carry out, as when what the visit runs on
// isn't what the placement made, is refused before anything is recorded, naming why:
// the session stays as it was. One the placement finds only once the stop has begun
// leaves the session stopping, which is known, and never unknown.
func TestAStopThatCannotBeginNamesWhyAndChangesNothing(t *testing.T) {
	t.Parallel()
	c, _, _, remote, start := setup(t)
	id := start.Source.ExecutionID
	before, err := c.Move(t.Context(), id, uuid.NewString(), testRemote)
	if err != nil || before.Phase != PhaseActive {
		t.Fatalf("active execution: %+v %v", before.Phase, err)
	}
	remote.cannotStop = &CannotStop{Cause: errors.New("fixture: the helper isn't the one this placement made")}
	ends := map[string]func(context.Context, string, string) (Record, error){
		"a stop": c.Finalize, "whole stop": c.FinalizeWhole,
		"a move": func(ctx context.Context, id, op string) (Record, error) { return c.Move(ctx, id, op, testLocal) },
	}
	for name, end := range ends {
		_, err := end(t.Context(), id, uuid.NewString())
		if refused, ok := errors.AsType[*CannotStop](err); !ok || refused.Cause == nil {
			t.Fatalf("%s that cannot begin: %v", name, err)
		}
		if after, err := c.Inspect(id); err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("%s that cannot begin changed the session: %+v %v", name, after.Phase, err)
		}
	}
	remote.stopRefused = true
	r, err := c.Finalize(t.Context(), id, uuid.NewString())
	if _, ok := errors.AsType[*CannotStop](err); !ok || r.Phase != PhaseStopping {
		t.Fatalf("stop refused once begun: %+v %v", r.Phase, err)
	}
	remote.cannotStop, remote.stopRefused = nil, false
	if r, err = c.Finalize(t.Context(), id, r.PendingOperation); err != nil || r.Phase != PhaseIdle {
		t.Fatalf("the stop goes on once it can: %+v %v", r.Phase, err)
	}
}
