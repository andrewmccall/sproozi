package placement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// stopAtDeadline stops a visit of kind, resumed from its sandbox's first turn
// or a first visit, whose supervisor reported report during the next turn.
// The stop follows the deadline only when expired.
func stopAtDeadline(t *testing.T, s *interrupted.Sandbox, first, expired bool, report string) session.Stopped {
	t.Helper()
	p, _, l, i := reachDeadline(t, s, first, expired, report)
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit == nil {
		t.Fatalf("stop: exit %+v: %v", stopped.Exit, err)
	}
	again, err := p.Stop(t.Context(), l, i)
	if err != nil || again.CheckpointDigest != stopped.CheckpointDigest || len(again.Workspace) != len(stopped.Workspace) {
		t.Fatalf("the stop's replay differs: %v", err)
	}
	return stopped
}

// reachDeadline is the visit stopAtDeadline stops.
func reachDeadline(t *testing.T, s *interrupted.Sandbox, first, expired bool, report string) (p *Placement, e *protocolExecutor, l session.Launch, i session.Incarnation) {
	t.Helper()
	var kube *admissionClient
	setUp := func(ahead time.Duration) (time.Time, error) {
		p, kube, e, l, _ = setupKind(t, s.Kind)
		meta, err := checkpoint.Inspect(s.Start, fixtureMax)
		if err != nil {
			return l.Deadline, err
		}
		e.data, e.meta = s.Start, meta
		l.Deadline, l.CheckpointDigest, l.ThreadID = time.Now().Add(ahead).UTC(), meta.SHA256, meta.ThreadID
		input := s.Start
		if first {
			l = freshLaunch(t, e, l, s.Start, "")
			input = e.initial
		}
		if i, err = p.Prepare(t.Context(), l, input); err != nil {
			return l.Deadline, err
		}
		return l.Deadline, p.Activate(t.Context(), l, i)
	}
	if expired {
		passDeadline(t, time.Second, setUp)
	} else if _, err := setUp(30 * time.Minute); err != nil {
		t.Fatal(err)
	}
	e.helperCaptures = func(ctx context.Context, args []string) ([]byte, error) {
		data, err := s.Capture(ctx, args)
		if errors.Is(err, interrupted.ErrOlder) {
			return nil, exitStatus(1)
		}
		if err != nil {
			return nil, exitStatus(checkpoint.CaptureExitCode(err))
		}
		return data, nil
	}
	endNative(t, p, kube, l, 137)
	e.logs = []byte(harness.NativeExitReportPrefix + report + "\n")
	return p, e, l, i
}

const deadlineReport = `{"code":-1,"cause":"deadline","thread":"` + interrupted.Thread + `"}`

// Every managed harness that reaches its deadline keeps its work on a cluster
// as it does on Docker, mid-turn and on a first visit too.
func TestEveryManagedHarnessIsSavedAtItsDeadline(t *testing.T) {
	t.Parallel()
	for _, kind := range harness.ManagedKinds() {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/first=%v", kind, first), func(t *testing.T) {
				t.Parallel()
				stopped := stopAtDeadline(t, interrupted.New(t, kind, fixtureInstruction), first, true, deadlineReport)
				if !stopped.Exit.Deadline || stopped.Exit.Lost != "" || stopped.ThreadID != interrupted.Thread {
					t.Fatalf("stopped in %q, exit %+v", stopped.ThreadID, stopped.Exit)
				}
				interrupted.CheckCheckpoint(t, stopped.Checkpoint, "after", true)
			})
		}
	}
}

// A sandbox that says its deadline passed before it did never reaches the
// capture that accepts a running turn: the visit keeps what it started from.
func TestOnlyAPassedDeadlineSavesARunningTurn(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeCodex, fixtureInstruction)
	stopped := stopAtDeadline(t, s, false, false, deadlineReport)
	if !slices.Equal(s.Operations, []string{helperCapture}) {
		t.Fatalf("captures %v", s.Operations)
	}
	interrupted.CheckCheckpoint(t, stopped.Checkpoint, "before", false)
}

// With the sandbox's clock behind, what stops it at its deadline is a signal
// that the supervisor does not know for the deadline. The session keeps the
// conversation it names, and without a name it is lost, never taken for none.
func TestASignalAtTheDeadlineSavesTheConversation(t *testing.T) {
	t.Parallel()
	for thread, lost := range map[string]session.Lost{interrupted.Thread: "", "": session.LostConversation} {
		for _, kind := range harness.ManagedKinds() {
			t.Run(fmt.Sprintf("%s/%q", kind, thread), func(t *testing.T) {
				t.Parallel()
				stopped := stopAtDeadline(t, interrupted.New(t, kind, fixtureInstruction), true, true,
					`{"code":-1,"cause":"terminated","thread":"`+thread+`"}`)
				if !stopped.Exit.Deadline || stopped.Exit.Lost != lost || stopped.ThreadID != thread ||
					(len(stopped.Checkpoint) != 0) != (thread != "") || (len(stopped.Workspace) != 0) != (thread == "") {
					t.Fatalf("stopped in %q, exit %+v", stopped.ThreadID, stopped.Exit)
				}
			})
		}
	}
}

// A conversation that cannot be read does not take the files with it, and an
// older helper keeps what it kept before.
func TestADeadlineKeepsWhatItCan(t *testing.T) {
	t.Parallel()
	const noThread = `{"code":-1,"cause":"deadline"}`
	for _, test := range []struct {
		name           string
		first          bool
		report         string
		damaged, older bool
		lost           session.Lost
		// files and checkpoint are the file each holds, empty for none.
		files, checkpoint string
	}{
		{"damaged conversation", false, deadlineReport, true, false, session.LostConversation, "", "after"},
		{"damaged conversation of a first visit", true, deadlineReport, true, false, session.LostConversation, "after", ""},
		{"first visit that never had a turn", true, noThread, false, false, "", "after", ""},
		{"older helper", false, deadlineReport, false, true, session.LostAll, "", "before"},
		{"older helper, first visit", true, noThread, false, true, session.LostAll, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeClaude, fixtureInstruction)
			s.Older = test.older
			if test.damaged {
				s.Rewrite(t, "{damaged}\n{}\n")
			}
			stopped := stopAtDeadline(t, s, test.first, true, test.report)
			if !stopped.Exit.Deadline || stopped.Exit.Lost != test.lost ||
				(len(stopped.Workspace) != 0) != (test.files != "") || (len(stopped.Checkpoint) != 0) != (test.checkpoint != "") {
				t.Fatalf("digest %q, %d files bytes, exit %+v", stopped.CheckpointDigest, len(stopped.Workspace), stopped.Exit)
			}
			if test.files != "" {
				interrupted.CheckFile(t, stopped.Workspace, test.files)
			}
			if test.checkpoint != "" {
				interrupted.CheckCheckpoint(t, stopped.Checkpoint, test.checkpoint, false)
			}
		})
	}
}

// An executor that fails once the files are kept still reports the conversation
// as lost when the stop is repeated.
func TestWhatADeadlineLostSurvivesACrash(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeClaude, fixtureInstruction)
	s.Rewrite(t, "{damaged}\n{}\n")
	p, e, l, i := reachDeadline(t, s, false, true, deadlineReport)
	capture := e.helperCaptures
	e.helperCaptures = func(context.Context, []string) ([]byte, error) { return nil, exitStatus(137) }
	if _, err := p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("a broken capture finished the stop")
	}
	e.helperCaptures = capture
	local, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.captureFiles(t.Context(), local, r, pod); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit.Lost != session.LostConversation {
		t.Fatalf("new files with the old conversation: exit %+v: %v", stopped.Exit, err)
	}
	interrupted.CheckCheckpoint(t, stopped.Checkpoint, "after", false)
}
