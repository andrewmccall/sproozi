package checkpoint_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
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
	const changed, killed = ended(checkpoint.ExitChatChanged), ended(137)
	many := make([]error, 20)
	for i := range many {
		many[i] = changed
	}
	for name, test := range map[string]struct {
		fails         []error
		runs          int
		saves, refuse bool
	}{
		"killed once":               {[]error{killed}, 2, true, false},
		"killed in every part":      {[]error{killed, killed, killed, killed, killed}, 6, true, false},
		"killed every time":         {[]error{killed, killed, killed, killed, killed, killed}, 6, false, true},
		"files that change":         {[]error{changed, changed, killed, changed}, 5, true, false},
		"files that always change":  {many, 10, false, false},
		"refused state":             {[]error{ended(checkpoint.ExitStateRefused)}, 1, false, true},
		"a failure of the machine":  {[]error{ended(checkpoint.ExitCaptureFailed)}, 1, false, false},
		"an exec that didn't start": {[]error{errors.New("no such container")}, 1, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runs := 0
			saved, err := checkpoint.Helper{
				Failed: func(err error) bool { return errors.Is(err, ended(1)) },
				Run: func(args []string, _ []byte) ([]byte, error) {
					if runs++; runs <= len(test.fails) {
						return nil, test.fails[runs-1]
					}
					return s.Capture(t.Context(), args)
				},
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
			// The check before a stop says it too, but not for a check that only failed.
			left, err := old.LeavesOut(visit, limit)
			if err != nil || !left.Valid() || left.Count != 1 || !strings.Contains(left.Listed[0].Reason, "only the open chat") {
				t.Errorf("before a stop: %+v, %v", left, err)
			}
			old.Run = func([]string, []byte) ([]byte, error) { return nil, errors.New("no space left on device") }
			old.Failed = func(error) bool { return true }
			if left, err = old.LeavesOut(visit, limit); err == nil || left != nil {
				t.Errorf("a check that failed: %+v, %v", left, err)
			}
		})
	}
}
