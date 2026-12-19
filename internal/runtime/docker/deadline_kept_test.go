package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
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
	v := deadlineVisit{f: newFakeDocker(), s: interrupted.New(t, kind, fixtureInstructions), log: &bytes.Buffer{}}
	v.f.helper = func(ctx context.Context, args []string) ([]byte, error) {
		data, err := v.s.Capture(ctx, args)
		if errors.Is(err, interrupted.ErrOlder) {
			return nil, exitCoded(1)
		}
		if err != nil {
			return nil, exitCoded(checkpoint.CaptureExitCode(err))
		}
		return data, nil
	}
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
	return v
}

func (v deadlineVisit) stop(t *testing.T) session.Stopped {
	t.Helper()
	stopped, err := v.p.Stop(t.Context(), v.l, v.i)
	if err != nil || stopped.Exit == nil {
		t.Fatalf("stop: exit %+v: %v", stopped.Exit, err)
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

// Only a deadline the placement's own clock confirms reaches the capture that
// accepts a running turn: not a sandbox that says so early, nor an agent that
// exited by itself.
func TestOnlyAPassedDeadlineSavesARunningTurn(t *testing.T) {
	t.Parallel()
	for name, report := range map[string]string{
		"claims the deadline early": deadlineReport,
		"exited by itself":          `{"code":0,"cause":"exited","thread":"` + interrupted.Thread + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newDeadlineVisit(t, harness.NativeCodex, false, report)
			v.p.now = func() time.Time { return v.l.Deadline.Add(-10 * time.Minute) }
			if stopped := v.stop(t); stopped.CheckpointDigest != "" || slices.Contains(v.s.Operations, "capture-interrupted") ||
				slices.Contains(v.s.Operations, "capture-files") {
				t.Fatalf("kept %q with %v", stopped.CheckpointDigest, v.s.Operations)
			}
		})
	}
}

// A conversation that cannot be read does not take the files with it, and an
// older helper keeps what it kept before.
func TestADeadlineKeepsWhatItCan(t *testing.T) {
	t.Parallel()
	damaged := func(t *testing.T, s *interrupted.Sandbox) { s.Rewrite(t, "{damaged}\n{}\n") }
	older := func(_ *testing.T, s *interrupted.Sandbox) { s.Older = true }
	noThread := `{"code":-1,"cause":"deadline"}`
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
		{"older helper, first visit", true, noThread, older, session.LostAll, false, ""},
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
