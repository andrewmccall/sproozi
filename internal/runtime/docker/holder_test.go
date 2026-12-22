package docker

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// holders are the visit's holder containers, and how many of them run.
func holders(f *fakeDocker) (all, running int) {
	for _, c := range f.containers {
		if strings.HasSuffix(c.Name, "-"+roleHolder) {
			all++
			if c.State.Running {
				running++
			}
		}
	}
	return all, running
}

// endHolders ends every holder, as its save-by time does.
func endHolders(f *fakeDocker) {
	for _, c := range f.containers {
		if strings.HasSuffix(c.Name, "-"+roleHolder) {
			c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
		}
	}
	f.settleVolumes()
}

// A visit's volume is held from its start. A helper killed while no stop runs, and
// then an agent that ends at its deadline, leave the work on the volume: the save of
// that end keeps it. Nothing is lost.
func TestAHelperKilledBeforeTheAgentEndsLosesNothing(t *testing.T) {
	t.Parallel()
	v := newDeadlineVisit(t, harness.NativeCodex, false, deadlineReport)
	killed := v.helper(t)
	killed.State.Running, killed.State.Pid, killed.State.Status, killed.State.ExitCode = false, 0, exitedStatus, 137
	v.f.settleVolumes()
	stopped := v.stop(t)
	if stopped.CheckpointDigest == "" || stopped.Exit.Lost == session.LostAll {
		t.Fatalf("stopped %q, exit %+v, log %q", stopped.CheckpointDigest, stopped.Exit, v.log)
	}
	if _, running := holders(v.f); running != 0 {
		t.Errorf("%d holders run on after the save", running)
	}
}

// The holder runs while the visit does, also when the agent ended by itself, and
// until the save is recorded; a stop and a cancel leave none behind.
func TestAVisitsHolderLastsUntilItsSave(t *testing.T) {
	t.Parallel()
	p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	if all, running := holders(f); all != 1 || running != 1 {
		t.Fatalf("a running visit has %d holders, %d running", all, running)
	}
	agent := f.containers[i.ResourceUID]
	agent.State.Running, agent.State.Pid, agent.State.Status = false, 0, exitedStatus
	f.settleVolumes()
	if _, running := holders(f); running != 1 {
		t.Fatalf("the holder ended with the agent")
	}
	if _, err := p.Stop(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	if all, _ := holders(f); all != 0 {
		t.Errorf("%d holders left after the save", all)
	}

	p, f, _, l, i = activeFixture(t, testutil.PrivateDir(t))
	if _, err := p.Abort(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	if all, _ := holders(f); all != 0 {
		t.Errorf("%d holders left after a cancel", all)
	}
}

// A cancel whose sealing or removal fails keeps the visit's containers for a later
// try, but none of them runs: its holder no longer keeps the discarded work in memory.
func TestACancelThatKeepsItsContainersLeavesNoHolderRunning(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*fakeDocker, *fakeAuthority){
		"sealing fails": func(_ *fakeDocker, a *fakeAuthority) { a.sealFail = true },
		"removal fails": func(f *fakeDocker, _ *fakeAuthority) { f.failRemove = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, f, a, l, i := activeFixture(t, testutil.PrivateDir(t))
			fail(f, a)
			_, _ = p.Abort(t.Context(), l, i)
			if all, running := holders(f); all == 0 || running != 0 {
				t.Fatalf("after the cancel %d holders are kept and %d run", all, running)
			}
		})
	}
}
