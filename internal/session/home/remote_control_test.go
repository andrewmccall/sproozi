package home

import (
	"context"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/google/uuid"
)

// Remote answers as a harness that connected, and records the launch.
func (p *placementFixture) Remote(_ context.Context, l session.Launch, _ session.Incarnation, on bool) (harness.RemoteStatus, error) {
	p.remoteName, p.remote = l.RemoteName, on
	if !on {
		return harness.RemoteStatus{State: harness.RemoteOff}, nil
	}
	return harness.RemoteStatus{State: harness.RemoteOn, Link: "https://claude.ai/code/session_Fixture"}, nil
}

func TestRemoteControlOfARunningSession(t *testing.T) {
	t.Parallel()
	s, p, _, repo := testService(t)
	id := uuid.NewString()
	if r := exchange(t, s, Request{Action: ActionRemoteOn, ID: id}); !r.UnknownSession {
		t.Fatalf("an unknown session: %+v", r)
	}
	startSetup(t, s, id, uuid.NewString(), repo)
	r := exchange(t, s, Request{Action: ActionRemoteOn, ID: id})
	if r.Error != "" || r.RemoteControl == nil || r.RemoteControl.State != harness.RemoteOn || !p.remote {
		t.Fatalf("on: %+v", r)
	}
	if !strings.HasSuffix(p.remoteName, " "+id[:8]) || !harness.ValidRemoteName(p.remoteName) {
		t.Fatalf("named %q", p.remoteName)
	}
	if r = exchange(t, s, Request{Action: ActionRemoteOff, ID: id}); r.Error != "" || p.remote {
		t.Fatalf("off: %+v", r)
	}
	if r = exchange(t, s, Request{Action: ActionStop, ID: id, OperationID: uuid.NewString()}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r = exchange(t, s, Request{Action: ActionRemoteOn, ID: id}); r.RemoteControl != nil || !strings.Contains(r.Error, "sproozi resume") {
		t.Fatalf("a stopped session: %+v", r)
	}
	// A resumed session runs as another execution, under the same name.
	named := p.remoteName
	if r = exchange(t, s, Request{Action: ActionResume, ID: id, OperationID: uuid.NewString()}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r = exchange(t, s, Request{Action: ActionRemoteOn, ID: id}); r.Error != "" || !p.remote || p.remoteName != named {
		t.Fatalf("a resumed session: %+v, named %q", r, p.remoteName)
	}
}
