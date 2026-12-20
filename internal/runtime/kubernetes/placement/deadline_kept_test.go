package placement

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// stopAtDeadline stops a visit of kind, resumed from its sandbox's first turn
// or a first visit, whose supervisor reported report during the next turn.
func stopAtDeadline(t *testing.T, s *interrupted.Sandbox, first bool, report string) session.Stopped {
	t.Helper()
	return stopAt(t, s, first, time.Second, report)
}

// stopAt stops it that long after its deadline, or before.
func stopAt(t *testing.T, s *interrupted.Sandbox, first bool, past time.Duration, report string) session.Stopped {
	t.Helper()
	p, _, l, i := reachDeadline(t, s, first, past, report)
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

// reachDeadline is the visit stopAt stops. Past its deadline, how far is the
// machine's speed.
func reachDeadline(t *testing.T, s *interrupted.Sandbox, first bool, past time.Duration, report string) (p *Placement, e *protocolExecutor, l session.Launch, i session.Incarnation) {
	t.Helper()
	return reachEnd(t, s, first, past, report, nil)
}

// reachEnd is reachDeadline for a visit that, with remote, has that remote
// control switched on before it ends.
func reachEnd(t *testing.T, s *interrupted.Sandbox, first bool, past time.Duration, report string, remote *harness.RemoteStatus) (p *Placement, e *protocolExecutor, l session.Launch, i session.Incarnation) {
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
		if remote != nil {
			p.config.RemoteControl, l.RemoteName, e.remote = true, "repository 0a7c5e1e", remote
		}
		if i, err = p.Prepare(t.Context(), l, input); err != nil {
			return l.Deadline, err
		}
		if err = p.Activate(t.Context(), l, i); err == nil && remote != nil {
			_, err = p.Remote(t.Context(), l, i, true)
		}
		return l.Deadline, err
	}
	if past >= 0 {
		passDeadline(t, time.Second, setUp)
	} else if _, err := setUp(-past); err != nil {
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
	e.noRoom = s.NoSpace // a check would hold the stop
	endNative(t, p, kube, l, 137)
	if report != "" {
		e.logs = []byte(harness.NativeExitReportPrefix + report + "\n")
	}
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
				stopped := stopAtDeadline(t, interrupted.New(t, kind, fixtureInstruction), first, deadlineReport)
				if !stopped.Exit.Deadline || stopped.Exit.Lost != "" || stopped.ThreadID != interrupted.Thread {
					t.Fatalf("stopped in %q, exit %+v", stopped.ThreadID, stopped.Exit)
				}
				interrupted.CheckCheckpoint(t, stopped.Checkpoint, "after", true)
			})
		}
	}
}

// A graceful stop whose reply was lost, so that it left no exit. The agent
// ended, so the stop finishes: a turn without an end is kept as interrupted, and
// a conversation that can't be saved doesn't take the files with it.
func TestAGracefulStopKeepsWhatItCan(t *testing.T) {
	t.Parallel()
	for _, state := range interrupted.States {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeCodex, fixtureInstruction)
			s.Leave(t, state)
			p, _, l, i := reachDeadline(t, s, false, -30*time.Minute, "")
			endNativeContainer(t, p, l)
			stopped, err := p.Stop(t.Context(), l, i)
			if err != nil {
				t.Fatal(err)
			}
			s.CheckGraceful(t, state, stopped)
		})
	}
}

// A stop of a session that nobody prompted has no conversation to keep, but
// keeps the files that were changed in it, as on Docker.
func TestAStopOfAnUnpromptedSessionKeepsItsFiles(t *testing.T) {
	t.Parallel()
	for _, state := range interrupted.UnpromptedStates {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeCodex, fixtureInstruction)
			s.LeaveUnprompted(t, state)
			p, _, l, i := reachDeadline(t, s, true, -30*time.Minute, "")
			endNativeContainer(t, p, l)
			stopped, err := p.Stop(t.Context(), l, i)
			if err != nil {
				t.Fatal(err)
			}
			s.CheckUnprompted(t, state, stopped)
		})
	}
}

// However an interactive visit ended, its stop finishes, what it kept agrees
// with itself, and the session says what it lost. The clock here is the
// machine's: past the deadline, before it within the skew allowed, and well
// before it.
func TestEveryEndingIsToldAsItIs(t *testing.T) {
	t.Parallel()
	interrupted.CheckEndings(t, fixtureInstruction, []time.Duration{-30 * time.Minute, -50 * time.Second, time.Second},
		func(t *testing.T, s *interrupted.Sandbox, e interrupted.Ending) session.Stopped {
			if !e.Crash {
				return stopAt(t, s, e.First, e.Past, e.Report())
			}
			p, x, l, i := reachDeadline(t, s, e.First, e.Past, e.Report())
			crashOnceKept(t, p, x, l, i)
			stopped, err := p.Stop(t.Context(), l, i)
			if err != nil {
				t.Fatal(err)
			}
			return stopped
		})
}

// crashOnceKept ends the visit's stop once it has decided what to keep, as when
// the executor dies before it records the stop.
func crashOnceKept(t *testing.T, p *Placement, e *protocolExecutor, l session.Launch, i session.Incarnation) {
	t.Helper()
	capture := e.helperCaptures
	e.helperCaptures = func(context.Context, []string) ([]byte, error) { return nil, exitStatus(checkpoint.ExitCaptureFailed) }
	if _, err := p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("a broken capture finished the stop")
	}
	e.helperCaptures = capture
	local, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err == nil {
		_, err = p.keep(t.Context(), local, r, pod)
	}
	if err != nil {
		t.Fatal(err)
	}
	e.helperCaptures = func(_ context.Context, args []string) ([]byte, error) {
		t.Errorf("the repeated stop decides again: %v", args)
		return capture(t.Context(), args)
	}
}

// A conversation that cannot be read does not take the files with it, and an
// older helper keeps what it kept before.
func TestADeadlineKeepsWhatItCan(t *testing.T) {
	t.Parallel()
	const noThread = `{"code":-1,"cause":"deadline","open":"none"}`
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
		{"older helper, first visit", true, deadlineReport, false, true, session.LostAll, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeClaude, fixtureInstruction)
			s.Older = test.older
			if test.damaged {
				s.Rewrite(t, "{damaged}\n{}\n")
			}
			stopped := stopAtDeadline(t, s, test.first, test.report)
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

// A visit whose agent ended, at its deadline or because the person quit it, has
// nobody to ask: what was open in it never holds its stop.
func TestAnEndedAgentHasNoOpenDialog(t *testing.T) {
	t.Parallel()
	s := interrupted.New(t, harness.NativeClaude, fixtureInstruction)
	p, e, l, i := reachDeadline(t, s, false, -30*time.Minute, `{"code":0,"cause":"exited","thread":"`+interrupted.Thread+`"}`)
	e.dialog = "an open dialog to be closed"
	if waiting, err := p.OpenDialog(t.Context(), l, i); err != nil || waiting != "" {
		t.Fatalf("waits for %q: %v", waiting, err)
	}
	if stopped, err := p.Stop(t.Context(), l, i); err != nil || stopped.Exit == nil || stopped.CheckpointDigest == "" {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
}
