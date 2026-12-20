package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// deadlineVisit is an active visit of kind, resumed from its first turn or a
// first visit, whose supervisor killed it during the next turn with cause.
type deadlineVisit struct {
	p   *Placement
	f   *fakeDocker
	l   session.Launch
	i   session.Incarnation
	s   *interrupted.Sandbox
	log *bytes.Buffer
	// past moves the placement's clock past the deadline.
	past func()
}

func newDeadlineVisit(t *testing.T, kind harness.NativeKind, first bool, report string) deadlineVisit {
	t.Helper()
	return newDeadlineVisitIn(t, interrupted.New(t, kind, fixtureInstructions), first, report)
}

func newDeadlineVisitIn(t *testing.T, s *interrupted.Sandbox, first bool, report string) deadlineVisit {
	t.Helper()
	v, kind := deadlineVisit{f: newFakeDocker(), s: s, log: &bytes.Buffer{}}, s.Kind
	v.f.helper = sandboxHelper(t, s)
	cfg := fixtureConfig()
	cfg.Harness = kind
	v.p = openFixtureWith(t, testutil.PrivateDir(t), v.f, &fakeAuthority{engine: v.f}, cfg)
	v.p.SetLog(v.log)
	v.l = fixtureLaunch(t, fixtureArtifact(t))
	v.l.Harness, v.l.InstructionDigest = kind, cfg.InstructionDigest
	input := v.s.Start
	if first {
		v.l.ThreadID, v.l.CheckpointDigest, input = "", "", []byte("workspace-continuity")
	} else {
		v.l.ThreadID, v.l.CheckpointDigest = interrupted.Thread, sha(string(input))
	}
	v.p.now, v.past = deadlineClock(v.l)
	var err error
	if v.i, err = v.p.Prepare(t.Context(), v.l, input); err != nil {
		t.Fatal(err)
	}
	if err = v.p.Activate(t.Context(), v.l, v.i); err != nil {
		t.Fatal(err)
	}
	c := v.f.containers[v.i.ResourceUID]
	c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
	c.logs = []byte(harness.NativeExitReportPrefix + report + "\n")
	if report == "" {
		// The supervisor was killed too.
		c.logs, c.State.ExitCode = nil, 137
	}
	return v
}

// sandboxHelper answers a checkpoint helper's captures from s.
func sandboxHelper(t *testing.T, s *interrupted.Sandbox) func(context.Context, []string) ([]byte, error) {
	return func(ctx context.Context, args []string) ([]byte, error) {
		data, err := s.Capture(ctx, args)
		if errors.Is(err, interrupted.ErrOlder) {
			return nil, exitCoded(1)
		}
		if err != nil {
			if !errors.Is(err, checkpoint.ErrStateRefused) {
				t.Logf("the capture failed: %v", err)
			}
			return nil, exitCoded(checkpoint.CaptureExitCode(err))
		}
		return data, nil
	}
}

func (v deadlineVisit) stop(t *testing.T) session.Stopped {
	t.Helper()
	stopped := v.stopGracefully(t)
	if stopped.Exit == nil {
		t.Fatal("the stop has no exit")
	}
	return stopped
}

// stopGracefully is stop for a visit that may leave no exit.
func (v deadlineVisit) stopGracefully(t *testing.T) session.Stopped {
	t.Helper()
	stopped, err := v.p.Stop(t.Context(), v.l, v.i)
	if err != nil {
		t.Fatal(err)
	}
	again, err := v.p.Stop(t.Context(), v.l, v.i)
	if err != nil || again.CheckpointDigest != stopped.CheckpointDigest || !bytes.Equal(again.Workspace, stopped.Workspace) {
		t.Fatalf("the stop's replay differs: %v", err)
	}
	return stopped
}

func sha(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

const deadlineReport = `{"code":-1,"cause":"deadline","thread":"` + interrupted.Thread + `"}`

// Every managed harness that reaches its deadline keeps its work, mid-turn and
// on a first visit too: what a deadline keeps does not depend on the harness.
func TestEveryManagedHarnessIsSavedAtItsDeadline(t *testing.T) {
	t.Parallel()
	for _, kind := range harness.ManagedKinds() {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/first=%v", kind, first), func(t *testing.T) {
				t.Parallel()
				v := newDeadlineVisit(t, kind, first, deadlineReport)
				v.past()
				stopped := v.stop(t)
				if !stopped.Exit.Deadline || stopped.Exit.Lost != "" || stopped.ThreadID != interrupted.Thread {
					t.Fatalf("stopped %+v, exit %+v, log %q", stopped, stopped.Exit, v.log)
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
			s := interrupted.New(t, harness.NativeCodex, fixtureInstructions)
			s.Leave(t, state)
			v := newDeadlineVisitIn(t, s, false, "")
			v.f.containers[v.i.ResourceUID].State.ExitCode = 0
			s.CheckGraceful(t, state, v.stopGracefully(t))
		})
	}
}

// A stop of a session that nobody prompted has no conversation to keep, but
// keeps the files that were changed in it.
func TestAStopOfAnUnpromptedSessionKeepsItsFiles(t *testing.T) {
	t.Parallel()
	for _, state := range interrupted.UnpromptedStates {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeCodex, fixtureInstructions)
			s.LeaveUnprompted(t, state)
			v := newDeadlineVisitIn(t, s, true, "")
			v.f.containers[v.i.ResourceUID].State.ExitCode = 0
			s.CheckUnprompted(t, state, v.stopGracefully(t))
		})
	}
}

// However an interactive visit ended, its stop finishes, what it kept agrees
// with itself, and the session says what it lost.
func TestEveryEndingIsToldAsItIs(t *testing.T) {
	t.Parallel()
	interrupted.CheckEndings(t, fixtureInstructions, []time.Duration{-10 * time.Minute, -10 * time.Second, 0, 10 * time.Second},
		func(t *testing.T, s *interrupted.Sandbox, e interrupted.Ending) session.Stopped {
			v := newDeadlineVisitIn(t, s, e.First, e.Report())
			v.p.now = func() time.Time { return v.l.Deadline.Add(e.Past) }
			v.f.noRoom = s.NoSpace // a check would hold the stop
			v.fill(t)
			if e.Crash {
				v.crash(t)
			}
			return v.stop(t)
		})
}

// fill puts the placement over its retention limit, which refuses only new visits.
func (v deadlineVisit) fill(t *testing.T) {
	t.Helper()
	path := filepath.Join(v.p.dir, "padding")
	if err := testutil.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, fixtureConfig().RetainedBytes); err != nil {
		t.Fatal(err)
	}
}

// crash ends the visit's stop once it has decided what to keep, as when the
// service dies before it records the stop.
func (v deadlineVisit) crash(t *testing.T) {
	t.Helper()
	capture := v.f.helper
	v.f.helper = func(context.Context, []string) ([]byte, error) { return nil, exitCoded(checkpoint.ExitCaptureFailed) }
	if _, err := v.p.Stop(t.Context(), v.l, v.i); err == nil {
		t.Fatal("a broken capture finished the stop")
	}
	v.f.helper = capture
	r, err := v.p.bound(v.l, v.i)
	if err == nil {
		err = v.p.keep(t.Context(), &r)
	}
	if err != nil {
		t.Fatal(err)
	}
	v.f.helper = func(_ context.Context, args []string) ([]byte, error) {
		t.Errorf("the repeated stop decides again: %v", args)
		return capture(t.Context(), args)
	}
}

// A conversation that cannot be read does not take the files with it, and an
// older helper keeps what it kept before.
func TestADeadlineKeepsWhatItCan(t *testing.T) {
	t.Parallel()
	damaged := func(t *testing.T, s *interrupted.Sandbox) { s.Rewrite(t, "{damaged}\n{}\n") }
	older := func(_ *testing.T, s *interrupted.Sandbox) { s.Older = true }
	noThread := `{"code":-1,"cause":"deadline","open":"none"}`
	for _, test := range []struct {
		name   string
		first  bool
		report string
		change func(*testing.T, *interrupted.Sandbox)
		lost   session.Lost
		// files: kept without a conversation; text: the file they hold, or
		// empty when nothing of the visit is kept.
		files bool
		text  string
	}{
		{"damaged conversation", false, deadlineReport, damaged, session.LostConversation, false, "after"},
		{"damaged conversation of a first visit", true, deadlineReport, damaged, session.LostConversation, true, "after"},
		{"first visit that never had a turn", true, noThread, nil, "", true, "after"},
		{"older helper", false, deadlineReport, older, session.LostAll, false, ""},
		{"older helper, first visit", true, deadlineReport, older, session.LostAll, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			v := newDeadlineVisit(t, harness.NativeClaude, test.first, test.report)
			if test.change != nil {
				test.change(t, v.s)
			}
			v.past()
			stopped := v.stop(t)
			if !stopped.Exit.Deadline || stopped.Exit.Lost != test.lost ||
				(len(stopped.Workspace) != 0) != test.files || (stopped.CheckpointDigest != "") != (test.text != "" && !test.files) {
				t.Fatalf("stopped %+v, exit %+v, log %q", stopped.CheckpointDigest, stopped.Exit, v.log)
			}
			if test.files {
				interrupted.CheckFile(t, stopped.Workspace, test.text)
			} else if test.text != "" {
				interrupted.CheckCheckpoint(t, stopped.Checkpoint, test.text, false)
			}
		})
	}
}

// helper is the visit's checkpoint helper container.
func (v deadlineVisit) helper(t *testing.T) *fakeContainer {
	t.Helper()
	for _, c := range v.f.containers {
		if c.Config.Cmd[0] == holdCommand {
			return c
		}
	}
	t.Fatal("the visit has no checkpoint helper")
	return nil
}

// The helper has ended by the time the service stops the visit: as the service
// was down for the whole of session.SaveGrace, or a v0.3.2 service made the
// helper to end at the deadline itself. The stop finishes, says work is lost
// and leaves what the visit started from, whatever the harness.
func TestAVisitWhoseHelperEndedUnsavedEndsHonestly(t *testing.T) {
	t.Parallel()
	for _, kind := range harness.ManagedKinds() {
		for _, first := range []bool{true, false} {
			for _, older := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/first=%v/older=%v", kind, first, older), func(t *testing.T) {
					t.Parallel()
					v := newDeadlineVisit(t, kind, first, deadlineReport)
					if older {
						v.helper(t).Config.Cmd = []string{"hold", "--deadline", v.l.Deadline.Format(time.RFC3339Nano)}
						v.past()
					} else {
						v.p.now = func() time.Time { return v.l.Deadline.Add(session.SaveGrace) }
					}
					stopped := v.stop(t)
					if !stopped.Exit.Failed() || stopped.Exit.Output != (*session.Exit)(nil).Unsaved().Output ||
						stopped.CheckpointDigest != "" || len(stopped.Workspace) != 0 || len(v.s.Operations) != 0 {
						t.Fatalf("stopped %+v, exit %+v, captures %v", stopped, stopped.Exit, v.s.Operations)
					}
				})
			}
		}
	}
}

// The same for a graceful stop of a session that nobody prompted: without its
// helper the files are gone, and it says so.
func TestAnUnpromptedSessionWithoutItsHelperSaysItsFilesAreLost(t *testing.T) {
	t.Parallel()
	v := newDeadlineVisit(t, harness.NativeCodex, true, "")
	v.f.containers[v.i.ResourceUID].State.ExitCode = 0
	v.p.now = func() time.Time { return v.l.Deadline.Add(session.SaveGrace) }
	stopped := v.stopGracefully(t)
	if stopped.Exit == nil || stopped.Exit.Lost != session.LostAll || len(stopped.Workspace) != 0 {
		t.Fatalf("stopped %+v, exit %+v", stopped, stopped.Exit)
	}
}

// A container whose command is neither this version's nor the older one is not
// the visit's helper.
func TestAHelperWithAnotherDeadlineIsRefused(t *testing.T) {
	t.Parallel()
	v := newDeadlineVisit(t, harness.NativeCodex, false, deadlineReport)
	v.helper(t).Config.Cmd[2] = v.l.Deadline.Add(time.Hour).Format(time.RFC3339Nano)
	v.past()
	if _, err := v.p.Stop(t.Context(), v.l, v.i); err == nil {
		t.Fatal("captured through a container with another deadline")
	}
}

// A visit whose agent ended, at its deadline or because the person quit it, has
// nobody to ask: what was open in it never holds its stop.
func TestAnEndedAgentHasNoOpenDialog(t *testing.T) {
	t.Parallel()
	v := newDeadlineVisit(t, harness.NativeClaude, false, `{"code":0,"cause":"exited","thread":"`+interrupted.Thread+`"}`)
	v.f.dialog = "an open dialog to be closed"
	if waiting, _ := v.p.OpenDialog(t.Context(), v.l, v.i); waiting != "" {
		t.Fatalf("waits for %q", waiting)
	}
	if stopped := v.stop(t); stopped.Exit == nil || stopped.CheckpointDigest == "" {
		t.Fatalf("stop: %+v", stopped)
	}
}

// A graceful stop still waits for a running turn, however long: that a turn
// without an end can be kept never ends one that can still finish.
func TestAGracefulStopWaitsForARunningTurn(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	f := newFakeDocker()
	f.capture, f.pendingQuiesce = data, true
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	l := fixtureLaunch(t, data)
	i, err := p.Prepare(t.Context(), l, data)
	if err == nil {
		err = p.Activate(t.Context(), l, i)
	}
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = p.Stop(t.Context(), l, i); !errors.Is(err, harness.ErrNativeTurnPending) {
			t.Fatalf("stop with a turn running: %v", err)
		}
	}
	if !f.containers[i.ResourceUID].State.Running {
		t.Fatal("the stop ended the agent")
	}
	for _, call := range f.calls {
		if strings.Contains(call, "checkpoint capture-") {
			t.Fatalf("the stop captured a running turn: %s", call)
		}
	}
	f.pendingQuiesce = false
	if stopped, err := p.Stop(t.Context(), l, i); err != nil || !bytes.Equal(stopped.Checkpoint, data) || stopped.Exit != nil {
		t.Fatalf("stop once the turn ended: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
}
