package docker

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// runningVisit is an active visit whose agent runs, and whose helper has been killed.
func runningVisit(t *testing.T) (*fakeDocker, *Placement, session.Launch, session.Incarnation) {
	t.Helper()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.containers {
		if strings.HasSuffix(c.Name, "-helper") {
			c.State.Running, c.State.Pid, c.State.Status, c.State.ExitCode = false, 0, exitedStatus, 137
		}
	}
	return f, p, l, i
}

// The volume is memory, which only a container that mounts it keeps. A helper killed
// alone while the agent runs is replaced, and takes the restore over, before the
// agent is stopped. No stop depends on an earlier one having got that far: one whose
// adopt failed is asked again by the next stop, which saves the work. A pair that is
// gone, or stands replaced by a link or a file (the helper reports each as nothing to
// take over), can never be saved from: the visit is lost at once, and the session
// resumes from its last save.
func TestAHelperKilledWhileTheAgentRunsIsReplacedFirst(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fails   int
		emptied bool
	}{
		"at once":                   {},
		"an adopt that failed once": {fails: 1},
		"a pair that is gone":       {emptied: true},
		"both":                      {fails: 1, emptied: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, p, l, i := runningVisit(t)
			f.adoptFails, f.volumeEmptied = c.fails, c.emptied
			stops := 0
			var stopped session.Stopped
			for err := error(nil); stops == 0 || err != nil; stops++ {
				if stops == 2 {
					t.Fatalf("still not stopped after two stops: %v", err)
				}
				stopped, err = p.Stop(t.Context(), l, i)
			}
			if stops != c.fails+1 {
				t.Errorf("stopped after %d stops", stops)
			}
			lost := stopped.Exit != nil && stopped.Exit.Lost == session.LostAll
			if lost != c.emptied || (stopped.CheckpointDigest == "") != c.emptied {
				t.Errorf("digest %q, exit %+v", stopped.CheckpointDigest, stopped.Exit)
			}
		})
	}
}

// A helper that ends while it saves, once the agent has stopped, leaves the volume to
// the holder that the stop started before the fence: a new helper takes the restore
// over and the save goes on. That is a failed try, not lost work.
func TestAHelperThatEndsWhileItSavesIsReplaced(t *testing.T) {
	t.Parallel()
	v := newDeadlineVisit(t, harness.NativeCodex, false, deadlineReport)
	killed := v.helper(t)
	capture := v.f.helper
	v.f.helper = func(ctx context.Context, args []string) ([]byte, error) {
		if killed.State.Running {
			killed.State.Running, killed.State.Pid, killed.State.Status, killed.State.ExitCode = false, 0, exitedStatus, 137
			return nil, exitCoded(137)
		}
		return capture(ctx, args)
	}
	stopped := v.stop(t)
	if stopped.CheckpointDigest == "" || stopped.Exit.Lost == session.LostAll {
		t.Fatalf("stopped %+v, exit %+v, log %q", stopped.CheckpointDigest, stopped.Exit, v.log)
	}
	for _, c := range v.f.containers {
		if strings.HasSuffix(c.Name, "-"+roleHolder) && (c.State.Running || slices.ContainsFunc(c.Mounts, func(m struct {
			Type, Name, Destination string
			RW                      bool
		}) bool {
			return m.RW
		})) {
			t.Errorf("the holder %+v runs on, or may write", c.State)
		}
	}
}
