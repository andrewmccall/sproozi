package checkpoint_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

const limit = 8 << 20

// helperOf runs the helper over a stopped sandbox.
func helperOf(t *testing.T, s *interrupted.Sandbox) checkpoint.Helper {
	return checkpoint.Helper{
		Run:    func(args []string, _ []byte) ([]byte, error) { return s.Capture(t.Context(), args) },
		Failed: func(err error) bool { return errors.Is(err, interrupted.ErrOlder) },
	}
}

// However a conversation was left, a session's capture keeps it with the files, and
// says which one it can't open again. A task's refuses one that proves no result.
func TestEveryHarnessSavesAConversationHoweverItWasLeft(t *testing.T) {
	t.Parallel()
	for _, kind := range harness.ManagedKinds() {
		for i, state := range interrupted.States {
			t.Run(string(kind)+"/"+string(state), func(t *testing.T) {
				t.Parallel()
				s := interrupted.New(t, kind)
				s.Leave(t, state)
				visit, err := checkpoint.OfVisit(kind, interrupted.Thread, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				saved, err := helperOf(t, s).Capture(visit, limit)
				if err != nil {
					t.Fatal(err)
				}
				var none *session.Exit
				s.CheckGraceful(t, state, session.Stopped{Checkpoint: saved.Data, CheckpointDigest: saved.SHA256,
					ThreadID: saved.ThreadID, Exit: none.Kept(session.Launch{}, session.KeptCapture, "", saved)})
				visit.Proven = true
				saved, err = helperOf(t, s).Capture(visit, limit)
				if i == 0 {
					interrupted.CheckCheckpoint(t, saved.Data, "after", false)
					if saved.Summary.FinalText != interrupted.Answer {
						t.Errorf("a task's answer is %q", saved.Summary.FinalText)
					}
				} else if !errors.Is(err, checkpoint.ErrStateRefused) {
					t.Errorf("a task's capture: %v", err)
				}
			})
		}
	}
}

// A workspace that doesn't fit is refused for good.
func TestAWorkspaceOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeCodex)
	_, err := checkpoint.Capture(t.Context(), new(bytes.Buffer), checkpoint.Selection{Harness: s.Kind, Home: s.Home,
		Workspace: s.Workspace}, 4)
	if !errors.Is(err, checkpoint.ErrStateRefused) {
		t.Fatalf("captured: %v", err)
	}
}

type ended int

func (e ended) Error() string { return "the helper ended" }
func (e ended) ExitCode() int { return int(e) }

// The helper is run again only when that can help, and a failure is the stopped
// state's only when it would stay.
func TestAFailedCaptureIsRepeatedOnlyWhenThatCanHelp(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeCodex)
	visit, err := checkpoint.OfVisit(s.Kind, interrupted.Thread, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	const changed, killed = ended(checkpoint.ExitTryAgain), ended(137)
	many := make([]error, 30)
	for i := range many {
		many[i] = changed
	}
	for name, test := range map[string]struct {
		fails         []error
		runs          int
		saves, refuse bool
	}{
		"killed once":               {[]error{killed}, 2, true, false},
		"killed in every part":      {slices.Repeat([]error{killed}, 10), 11, true, false},
		"killed every time":         {slices.Repeat([]error{killed}, 11), 11, false, true},
		"files that change":         {[]error{changed, changed, killed, changed}, 5, true, false},
		"files that always change":  {many, 20, false, false},
		"refused state":             {[]error{ended(checkpoint.ExitStateRefused)}, 1, false, true},
		"a failure of the machine":  {[]error{ended(checkpoint.ExitCaptureFailed)}, 1, false, false},
		"an exec that didn't start": {[]error{errors.New("no such container")}, 1, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runs := 0
			saved, err := checkpoint.Helper{
				Failed: func(err error) bool { return errors.Is(err, ended(1)) },
				Run: current(func(args []string, _ []byte) ([]byte, error) {
					if runs++; runs <= len(test.fails) {
						return nil, test.fails[runs-1]
					}
					return s.Capture(t.Context(), args)
				}),
			}.Capture(visit, limit)
			if runs != test.runs || (err == nil) != test.saves || errors.Is(err, checkpoint.ErrStateRefused) != test.refuse {
				t.Errorf("ran %d times: %d bytes, %v", runs, len(saved.Data), err)
			}
		})
	}
}

// An earlier release's helper, in which a session may still run, saves a
// conversation whose turn ended and refuses anything else for good. It can't
// restore a session of this release.
func TestAnEarlierHelper(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		state  interrupted.State
		thread string
		saves  bool
	}{
		"ended turn":      {interrupted.States[0], interrupted.Thread, true},
		"cut turn":        {interrupted.States[1], interrupted.Thread, false},
		"no conversation": {interrupted.States[0], "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeClaude)
			s.Leave(t, test.state)
			s.Older = true
			visit, err := checkpoint.OfVisit(s.Kind, test.thread, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := helperOf(t, s).Capture(visit, limit)
			if test.saves {
				if err != nil {
					t.Fatal(err)
				}
				interrupted.CheckCheckpoint(t, saved.Data, "after", false)
				// The saved file doesn't say so itself, and is the same one when read again.
				again, err := checkpoint.Inspect(saved.Data, limit)
				if err != nil || !saved.OnlyOpen || again.OnlyOpen || !saved.Equal(again) {
					t.Errorf("it saved %+v, and reads as %+v, %v", saved.Metadata, again, err)
				}
			} else if !errors.Is(err, checkpoint.ErrStateRefused) {
				t.Errorf("saved: %v", err)
			}
			old := checkpoint.Helper{Failed: helperOf(t, s).Failed,
				Run: func([]string, []byte) ([]byte, error) { return nil, interrupted.ErrOlder }}
			if err = old.Prepare(s.Kind, test.thread, strings.Repeat("0", 64), nil, limit); !errors.Is(err, checkpoint.ErrOlderHelper) {
				t.Errorf("restored: %v", err)
			}
			// The check before a stop holds nothing for it: the stop says it when it ends.
			left, err := old.LeavesOut(visit, limit)
			if err != nil || left != nil {
				t.Errorf("before a stop: %+v, %v", left, err)
			}
			old.Run = current(func([]string, []byte) ([]byte, error) { return nil, errors.New("no space left on device") })
			old.Failed = func(error) bool { return true }
			if left, err = old.LeavesOut(visit, limit); err == nil || left != nil {
				t.Errorf("a check that failed: %+v, %v", left, err)
			}
		})
	}
}

// A stop's tries share one budget, each with less of what is left, and say what they do.
func TestAStopsTriesShareOneBudget(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeCodex)
	visit, err := checkpoint.OfVisit(s.Kind, interrupted.Thread, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var timeouts []string
	var hurried []bool
	var told []string
	_, err = checkpoint.Helper{
		Failed:   func(error) bool { return false },
		Progress: func(text string) { told = append(told, text) },
		Run: current(func(args []string, _ []byte) ([]byte, error) {
			timeouts = append(timeouts, args[slices.Index(args, "--timeout")+1])
			hurried = append(hurried, slices.Contains(args, "--hurried"))
			if len(timeouts) < 3 {
				return nil, ended(checkpoint.ExitTryAgain)
			}
			return s.Capture(t.Context(), args)
		}),
	}.Capture(visit, limit)
	if err != nil {
		t.Fatal(err)
	}
	// Each try runs at once here, so the budget's 10 minutes are all still there.
	if !slices.Equal(timeouts, []string{"4m0s", "4m0s", "4m0s"}) || slices.Contains(hurried, true) {
		t.Errorf("timeouts %v, hurried %v", timeouts, hurried)
	}
	// From the first try on: a running save is never shown as a wait.
	if len(told) != 3 || !strings.Contains(told[0], "the first try") || !strings.Contains(told[2], "try 3") ||
		!strings.Contains(told[2], "saves what it can") {
		t.Errorf("told %q", told)
	}
	late := visit.SavedBy(deadline.At(time.Now().Add(time.Minute)))
	_, _ = checkpoint.Helper{Failed: func(error) bool { return false }, Run: current(func(args []string, _ []byte) ([]byte, error) {
		timeouts = append(timeouts[:0], args[slices.Index(args, "--timeout")+1])
		hurried = append(hurried[:0], slices.Contains(args, "--hurried"))
		return s.Capture(t.Context(), args)
	})}.Capture(late, limit)
	if timeouts[0] != "36s" || !hurried[0] {
		t.Errorf("before a deadline: %v %v", timeouts, hurried)
	}
	// Once the time is spent, tries go on only while they can step down, and the stop
	// can be repeated.
	tries := 0
	_, err = checkpoint.Helper{Failed: func(error) bool { return false }, Run: current(func([]string, []byte) ([]byte, error) {
		tries++
		return nil, ended(checkpoint.ExitTryAgain)
	})}.Capture(visit.SavedBy(deadline.At(time.Now().Add(-time.Second))), limit)
	if tries != 6 || errors.Is(err, checkpoint.ErrStateRefused) || !strings.Contains(err.Error(), "time ran out") {
		t.Errorf("after the time: %d tries, %v", tries, err)
	}
}

// current answers the question of which release the helper is as this release's
// helper does, and leaves the rest to run.
func current(run func([]string, []byte) ([]byte, error)) func([]string, []byte) ([]byte, error) {
	return func(args []string, input []byte) ([]byte, error) {
		if args[0] == checkpoint.VersionCommand {
			return []byte(strconv.Itoa(checkpoint.FormatVersion) + "\n"), nil
		}
		return run(args, input)
	}
}

// How a try ends never makes the helper an earlier release's: only its answer to the
// question does, before the first try. A try that ends as such a helper's command
// would is the stop's failure, to be repeated.
func TestATryNeverMakesTheHelperAnEarlierOne(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeCodex)
	visit, err := checkpoint.OfVisit(s.Kind, interrupted.Thread, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	_, err = checkpoint.Helper{
		// As a placement that takes every exit 1 for the helper's own.
		Failed: func(err error) bool { return errors.Is(err, ended(1)) },
		Run: current(func(args []string, _ []byte) ([]byte, error) {
			ran = append(ran, args[0])
			return nil, ended(1)
		}),
	}.Capture(visit, limit)
	if err == nil || errors.Is(err, checkpoint.ErrOlderHelper) || errors.Is(err, checkpoint.ErrStateRefused) ||
		!slices.Equal(ran, []string{checkpoint.CaptureCommand}) {
		t.Errorf("ran %v: %v", ran, err)
	}
	// A helper that doesn't answer is no earlier one either.
	_, err = checkpoint.Helper{Failed: func(err error) bool { return errors.Is(err, ended(1)) }, Run: func([]string, []byte) ([]byte, error) {
		return nil, ended(137)
	}}.Capture(visit, limit)
	if err == nil || errors.Is(err, checkpoint.ErrOlderHelper) || !strings.Contains(err.Error(), "which release") {
		t.Errorf("without an answer: %v", err)
	}
}

// Each run of the helper is bound, so that a call whose output nobody reads can't
// hold the stop: a try by its own time and the grace, the question of the release by
// the grace alone, and an earlier release's capture by what is left of the budget.
func TestEveryCallToTheHelperIsBound(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]time.Duration{
		checkpoint.CaptureCommand + " --harness codex --timeout 4m0s": 4*time.Minute + checkpoint.HelperGrace,
		checkpoint.VersionCommand:                                     checkpoint.HelperGrace,
		"capture-stopped --harness codex":                             checkpoint.StopBudget - checkpoint.HelperGrace,
	} {
		ctx, cancel := checkpoint.CallContext(t.Context(), strings.Fields(args))
		at, ok := ctx.Deadline()
		cancel()
		if left := time.Until(at); !ok || left > want || left < want-time.Minute {
			t.Errorf("%s: %v left", args, left)
		}
	}
	// No bound of its own: the guard against a capture that never ends doesn't apply.
	ctx, cancel := checkpoint.CallContext(t.Context(), []string{checkpoint.PrepareCommand})
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Error("a restore is bound")
	}
}

// A try whose call its own bound ended, as when output nobody reads holds it, is a
// failed try: the next one goes on within the same stop and saves.
func TestATryEndedByItsBoundIsTriedAgain(t *testing.T) {
	t.Parallel()
	// The bound marks a call that it ended, and only that one.
	hung := func(call context.Context) ([]byte, error) { <-call.Done(); return nil, call.Err() }
	short := []string{checkpoint.CaptureCommand, "--timeout", (10*time.Millisecond - checkpoint.HelperGrace).String()}
	if _, err := checkpoint.BoundCall(t.Context(), short, hung); !errors.Is(err, checkpoint.ErrCallCutShort) {
		t.Errorf("a call ended by its bound: %v", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := checkpoint.BoundCall(gone, short, hung); errors.Is(err, checkpoint.ErrCallCutShort) {
		t.Errorf("a call whose stop ended: %v", err)
	}
	s := interrupted.New(t, harness.NativeCodex)
	visit, err := checkpoint.OfVisit(s.Kind, interrupted.Thread, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	tries := 0
	_, err = checkpoint.Helper{Failed: func(err error) bool { return errors.Is(err, ended(1)) },
		Run: current(func(args []string, _ []byte) ([]byte, error) {
			if tries++; tries == 1 {
				return nil, fmt.Errorf("%w: signal: killed", checkpoint.ErrCallCutShort)
			}
			return s.Capture(t.Context(), args)
		})}.Capture(visit, limit)
	if err != nil || tries != 2 {
		t.Errorf("after %d tries: %v", tries, err)
	}
}

// A save is shown as one from before the helper says which release it is: a question
// that hangs is never shown as a wait for the agent.
func TestASaveIsShownBeforeTheHelperSaysItsRelease(t *testing.T) {
	t.Parallel()
	visit, err := checkpoint.OfVisit(harness.NativeCodex, interrupted.Thread, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	toldFirst := false
	_, _ = checkpoint.Helper{
		Failed:   func(error) bool { return false },
		Progress: func(text string) { told = append(told, text) },
		Run: func(args []string, _ []byte) ([]byte, error) {
			if args[0] == checkpoint.VersionCommand {
				toldFirst = len(told) == 1 && strings.Contains(told[0], "the first try")
			}
			return nil, checkpoint.ErrCallCutShort
		},
	}.Capture(visit, limit)
	if !toldFirst {
		t.Errorf("told %q before the question", told)
	}
}
