package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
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
		{"graceful stop of an interactive visit", VisitEnd{Interactive: true, Conversation: true}, KeptCapture, KeptInput},
		{"turnless first visit", VisitEnd{First: true, Turnless: true}, KeptWorkspace, 0},
		{"turnless first visit that exited", VisitEnd{First: true, Turnless: true, Exited: true, ProvesCompletion: true}, KeptWorkspace, 0},
		{"interactive visit that exited with a conversation", VisitEnd{Exited: true, Interactive: true, Conversation: true}, KeptCapture, KeptInput},
		{"interactive first visit that exited with a conversation", VisitEnd{First: true, Exited: true, Interactive: true, Conversation: true}, KeptCapture, KeptWorkspace},
		{"interactive first visit that exited without one", VisitEnd{First: true, Turnless: true, Exited: true, Interactive: true}, KeptCapture, KeptWorkspace},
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
	invalid := checkpoint.RefuseState(errors.New("captured checkpoint invalid"))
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
// state and however it ended. Any other stop that does not capture keeps what the
// visit started from, a capture falls back to the same, and a task's stopped
// container whose state proves nothing is never captured. A refused capture is not
// tried again.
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
		proven := !e.Turnless && (!e.Exited || e.ProvesCompletion && e.Conversation)
		if captures := keep == KeptCapture; captures != (e.Interactive || proven) ||
			captures && onFailure != start || !captures && (keep != start || onFailure != 0) {
			t.Fatalf("%+v keeps the %v, else the %v", e, keep, onFailure)
		}
		tried := 0
		kept, err := Keep(t.Context(), e, func() error {
			tried++
			return checkpoint.ErrStateRefused
		}, func(Kept, error) {})
		if err != nil || kept != start || tried > 1 {
			t.Fatalf("%+v kept the %v after %d captures: %v", e, kept, tried, err)
		}
	}
}

// A helper of an earlier release that can't save a visit after a graceful stop fails
// the stop, as it did under that release, rather than giving the work up. After any
// other end, as then, the session keeps what the visit started from.
func TestAnEarlierHelperLosesNoMoreThanItDid(t *testing.T) {
	t.Parallel()
	refused := checkpoint.RefuseState(errors.New("exit status 65"))
	older := fmt.Errorf("%w: %w", checkpoint.ErrOlderHelper, refused)
	for name, test := range map[string]struct {
		end  VisitEnd
		err  error
		want Kept
	}{
		"stopped":                     {VisitEnd{Interactive: true, Conversation: true}, older, 0},
		"exited":                      {VisitEnd{Interactive: true, Conversation: true, Exited: true}, older, KeptInput},
		"no conversation":             {VisitEnd{Interactive: true, First: true, Turnless: true}, older, KeptWorkspace},
		"stopped, in a current image": {VisitEnd{Interactive: true, Conversation: true}, refused, KeptInput},
	} {
		kept, err := Keep(t.Context(), test.end, func() error { return test.err }, func(Kept, error) {})
		if kept != test.want || (err != nil) != (test.want == 0) {
			t.Errorf("%s: kept %v, %v; want %v", name, kept, err, test.want)
		}
	}
}

// A visit whose save helper ended says that helper ended, not its sandbox, which may
// still run, and that the work since the last save is lost.
func TestAnUnsavedExitNamesTheSaveHelper(t *testing.T) {
	t.Parallel()
	exit := (&Exit{Code: 137}).Unsaved()
	if strings.Contains(exit.Output, "sandbox ended") || !strings.Contains(exit.Output, "helper that saves") ||
		!strings.Contains(exit.Output, "since the session's last save is lost") || exit.Code != 137 ||
		exit.Lost != LostAll {
		t.Fatalf("unsaved exit: %+v", exit)
	}
}
