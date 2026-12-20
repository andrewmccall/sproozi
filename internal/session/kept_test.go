package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// The exit rule both placements share (ADR 0083, ADR 0101): what a stopped
// visit keeps, and what it keeps when its capture fails.
func TestStopKeeps(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		end       VisitEnd
		keep      Kept
		onFailure Kept
	}{
		{"graceful resumed visit", VisitEnd{Conversation: true}, KeptCapture, KeptInput},
		{"graceful first visit with a conversation", VisitEnd{First: true, Conversation: true}, KeptCapture, KeptWorkspace},
		{"graceful first visit of a harness that proves completion", VisitEnd{First: true, ProvesCompletion: true, Conversation: true}, KeptCapture, KeptWorkspace},
		{"graceful stop of an interactive visit", VisitEnd{Interactive: true, Conversation: true}, KeptCapture, KeptFiles},
		{"turnless first visit", VisitEnd{First: true, Turnless: true}, KeptWorkspace, 0},
		{"turnless first visit that exited", VisitEnd{First: true, Turnless: true, Exited: true, ProvesCompletion: true}, KeptWorkspace, 0},
		{"interactive visit that exited with a conversation", VisitEnd{Exited: true, Interactive: true, Conversation: true}, KeptCapture, KeptFiles},
		{"interactive first visit that exited with a conversation", VisitEnd{First: true, Exited: true, Interactive: true, Conversation: true}, KeptCapture, KeptFiles},
		{"interactive first visit that exited without one", VisitEnd{First: true, Turnless: true, Exited: true, Interactive: true}, KeptFiles, KeptWorkspace},
		{"exited resumed visit whose state proves completion", VisitEnd{Exited: true, ProvesCompletion: true, Conversation: true}, KeptCapture, KeptInput},
		{"exited first visit whose state proves completion", VisitEnd{First: true, Exited: true, ProvesCompletion: true, Conversation: true}, KeptCapture, KeptWorkspace},
		{"exited resumed visit whose state proves nothing", VisitEnd{Exited: true, Conversation: true}, KeptInput, 0},
		// A conversation bound before the harness exited is never claimed
		// from a stopped container whose state proves nothing (ADR 0011).
		{"exited first visit with a bound conversation whose state proves nothing", VisitEnd{First: true, Exited: true, Conversation: true}, KeptWorkspace, 0},
		{"exited first visit without a conversation", VisitEnd{First: true, Exited: true, ProvesCompletion: true}, KeptWorkspace, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			keep, onFailure := StopKeeps(test.end)
			if keep != test.keep || onFailure != test.onFailure {
				t.Fatalf("StopKeeps(%+v) = %v, %v; want %v, %v", test.end, keep, onFailure, test.keep, test.onFailure)
			}
		})
	}
}

// Only a failure of the captured state itself falls back, and only while the
// stop's context lives: a helper, exec or storage failure, or a capture cut
// off by the stop's bound or an abort, fails the stop so its retry captures.
func TestFallsBackOnlyOnAnInvalidStateWhileTheStopLives(t *testing.T) {
	t.Parallel()
	invalid := fmt.Errorf("%w: captured checkpoint invalid", ErrUncapturable)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name      string
		ctx       context.Context
		err       error
		onFailure Kept
		want      bool
	}{
		{"invalid state after an exit", t.Context(), invalid, KeptInput, true},
		{"invalid state of a first visit after an exit", t.Context(), invalid, KeptWorkspace, true},
		{"nothing to fall back to", t.Context(), invalid, 0, false},
		{"helper or exec failure", t.Context(), errors.New("placement: fixed command unavailable"), KeptInput, false},
		{"stop's context ended", ended, invalid, KeptInput, false},
		{"capture cut off by the context", ended, context.Canceled, KeptInput, false},
	} {
		if got := FallsBack(test.ctx, test.err, test.onFailure); got != test.want {
			t.Errorf("%s: FallsBack = %v, want %v", test.name, got, test.want)
		}
	}
}

// Over every input: an interactive visit is captured whatever its harness and
// state and however it ended, its files alone when it had no conversation, and
// loses at most its conversation to a refusal. Any other stop that does not capture keeps what the
// visit started from, a capture falls back to the same, and a task's stopped
// container whose state proves nothing is never captured.
func TestStopKeepsOverEveryInput(t *testing.T) {
	t.Parallel()
	for bits := range 64 {
		e := VisitEnd{First: bits&1 != 0, Turnless: bits&2 != 0, Exited: bits&4 != 0, ProvesCompletion: bits&8 != 0, Conversation: bits&16 != 0,
			Interactive: bits&32 != 0}
		keep, onFailure := StopKeeps(e)
		start := KeptInput
		if e.First {
			start = KeptWorkspace
		}
		switch {
		case e.Interactive && e.Exited && e.Conversation:
			if keep != KeptCapture || onFailure != KeptFiles {
				t.Fatalf("%+v keeps %v, %v", e, keep, onFailure)
			}
		case e.Interactive && (e.Exited || e.Turnless):
			if keep != KeptFiles || onFailure != start {
				t.Fatalf("%+v keeps %v, %v", e, keep, onFailure)
			}
		case keep != KeptCapture && (keep != start || onFailure != 0):
			t.Fatalf("%+v keeps %v, %v without capturing", e, keep, onFailure)
		case keep == KeptCapture && e.Interactive && onFailure != KeptFiles, keep == KeptCapture && !e.Interactive && onFailure != start:
			t.Fatalf("%+v falls back to %v", e, onFailure)
		case keep == KeptCapture && e.Exited && (!e.ProvesCompletion || !e.Conversation):
			t.Fatalf("%+v captures a stopped container that proves no conversation", e)
		case keep == KeptCapture && e.Turnless:
			t.Fatalf("%+v captures a turnless visit", e)
		}
	}
}

// A stop ends however many captures are refused: it tries each at most once, and
// then keeps what the visit started from.
func TestKeepEndsWhenNothingCanBeCaptured(t *testing.T) {
	t.Parallel()
	for bits := range 64 {
		e := VisitEnd{First: bits&1 != 0, Turnless: bits&2 != 0, Exited: bits&4 != 0, ProvesCompletion: bits&8 != 0, Conversation: bits&16 != 0,
			Interactive: bits&32 != 0}
		var tried []Kept
		kept, err := Keep(t.Context(), e, func(k Kept) error {
			if slices.Contains(tried, k) {
				t.Fatalf("%+v captures the %v again", e, k)
			}
			tried = append(tried, k)
			return ErrUncapturable
		}, func(Kept, error) {})
		if err != nil || kept != e.start() {
			t.Fatalf("%+v kept the %v after %v: %v", e, kept, tried, err)
		}
	}
}

// A stop waits before it ends the harness only when a person can save the work
// by raising the limit or making room. A check that fails, or that the sandbox makes last,
// never holds it, and neither does a task.
func TestHoldUntilItSaves(t *testing.T) {
	t.Parallel()
	answers := func(fit checkpoint.Fit, err error) func(context.Context) (checkpoint.Fit, error) {
		return func(context.Context) (checkpoint.Fit, error) { return fit, err }
	}
	for name, tc := range map[string]struct {
		task  string
		check func(context.Context) (checkpoint.Fit, error)
		waits string
	}{
		"fits":                  {"", answers(checkpoint.FitSaves, nil), ""},
		"a higher limit saves":  {"", answers(checkpoint.FitOverLimit, nil), "a higher limit"},
		"more room saves":       {"", answers(checkpoint.FitNoRoom, nil), "room"},
		"a task without room":   {"do it", answers(checkpoint.FitNoRoom, nil), ""},
		"a task over the limit": {"do it", answers(checkpoint.FitOverLimit, nil), ""},
		"no limit saves":        {"", answers(checkpoint.FitTooLarge, nil), ""},
		"damaged":               {"", answers(checkpoint.FitDamaged, nil), ""},
		"the check failed":      {"", answers("", errors.New("older helper")), ""},
		"the check never ends": {"", func(ctx context.Context) (checkpoint.Fit, error) {
			<-ctx.Done()
			return checkpoint.FitOverLimit, ctx.Err()
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := HoldUntilItSaves(t.Context(), Launch{Task: tc.task}, Remedies{Limit: "a higher limit", Room: "room"}, tc.check)
				pending, held := errors.AsType[*harness.NativeTurnPending](err)
				if held != (tc.waits != "") || !held && err != nil || held && pending.Waiting != tc.waits {
					t.Fatalf("got %v, want %q", err, tc.waits)
				}
			})
		})
	}
}

// A task must prove its result, so no capture of its visit accepts an unfinished
// turn. A session's accepts any.
func TestOnlyASessionsUnfinishedTurnIsAccepted(t *testing.T) {
	t.Parallel()
	if turn := (Launch{Task: "task"}).UnendedTurn(); turn != "" {
		t.Errorf("a task's capture accepts the unfinished turn %q", turn)
	}
	if turn := (Launch{}).UnendedTurn(); turn != harness.AnyTurn {
		t.Errorf("a session's capture accepts only the unfinished turn %q", turn)
	}
}
