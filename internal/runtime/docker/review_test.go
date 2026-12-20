package docker

import (
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Nobody can put anything right in an agent that has ended, so its visit is not checked.
func TestTheCheckAsksNoEndedAgent(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	inc, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, inc); err != nil {
		t.Fatal(err)
	}
	f.dialog = "an open dialog to be closed"
	agent := f.containers[inc.ResourceUID]
	agent.State.Running, agent.State.Pid, agent.State.Status = false, 0, exitedStatus
	if omitted, err := p.LeavesOut(t.Context(), l, inc); err != nil || omitted != nil {
		t.Errorf("an ended agent: %+v, %v", omitted, err)
	}
}
