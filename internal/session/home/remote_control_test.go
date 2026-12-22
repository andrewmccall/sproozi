package home

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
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
	shown := func(want bool) {
		t.Helper()
		status, list := exchange(t, s, Request{Action: ActionStatus, ID: id}), exchange(t, s, Request{Action: ActionSessions})
		if status.Status == nil || len(list.Sessions) != 1 || status.Status.RemoteOn != want || list.Sessions[0].RemoteOn != want {
			t.Fatalf("want it shown %v: %+v %+v", want, status.Status, list.Sessions)
		}
	}
	shown(false)
	r := exchange(t, s, Request{Action: ActionRemoteOn, ID: id})
	if r.Error != "" || r.RemoteControl == nil || r.RemoteControl.State != harness.RemoteOn || !p.remote {
		t.Fatalf("on: %+v", r)
	}
	shown(true)
	if r = exchange(t, s, Request{Action: ActionRemoteOff, ID: id}); r.Error != "" || p.remote {
		t.Fatalf("off: %+v", r)
	}
	shown(false)
	if r = exchange(t, s, Request{Action: ActionRemoteOn, ID: id}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r = exchange(t, s, Request{Action: ActionStop, ID: id, OperationID: uuid.NewString()}); r.Error != "" {
		t.Fatal(r.Error)
	}
	shown(false)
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

// Only an execution that can have remote control is launched with the name
// that its vendor lists: one of a harness with remote control, and, where that
// needs its own launch, only when the person asked for it.
func TestOnlyARemoteControlledLaunchIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind  harness.NativeKind
		asked bool
	}{{harness.NativeCodex, false}, {harness.NativeCodex, true}, {harness.NativeClaude, false}, {harness.NativeClaude, true}} {
		kind := tc.kind
		t.Run(fmt.Sprintf("%s asked %v", kind, tc.asked), func(t *testing.T) {
			t.Parallel()
			s, _, _, repo := testService(t)
			s.config.Local.Harness, s.stacks[0].config.Harness = kind, kind
			id := uuid.NewString()
			if _, err := s.StartWithMaxDuration(t.Context(), id, uuid.NewString(), repo, "", nil, nil, "", "", tc.asked); err != nil {
				t.Fatal(err)
			}
			r, err := s.coordinator.Inspect(id)
			if err != nil {
				t.Fatal(err)
			}
			l := *r.Operations[0].Launch
			named := strings.HasSuffix(l.RemoteName, " "+id[:8]) && harness.ValidRemoteName(l.RemoteName)
			if l.Harness != kind || named != harness.LaunchesRemote(kind, tc.asked) || !named && l.RemoteName != "" {
				t.Fatalf("%s is named %q", l.Harness, l.RemoteName)
			}
			// A resume is asked again, and keeps the repository in the name.
			c, err := s.readCatalog(id)
			if err != nil {
				t.Fatal(err)
			}
			c.Committed = session.Stopped{Launch: l}
			for _, asked := range []bool{false, true} {
				if name := c.remoteName(asked); name != harness.RemoteName(kind, filepath.Base(repo), id, asked) {
					t.Fatalf("its resume, asked %v, is named %q", asked, name)
				}
			}
			if listed, err := s.Sessions(work.SessionQuery{}); err != nil || len(listed) != 1 || listed[0].RemoteName != l.RemoteName {
				t.Fatalf("listed as %+v, %v", listed, err)
			}
		})
	}
}

// Whoever still waits for remote control after it was switched off learns that,
// and a session that ended, by itself or at its deadline, is no longer shown as
// on.
func TestAnEndedSessionHasNoRemoteControl(t *testing.T) {
	t.Parallel()
	for _, atDeadline := range []bool{true, false} {
		t.Run(fmt.Sprintf("deadline=%v", atDeadline), func(t *testing.T) {
			t.Parallel()
			s, p, _, repo := testService(t)
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			ask := func(action string) *harness.RemoteStatus {
				t.Helper()
				r := exchange(t, s, Request{Action: action, ID: id})
				if r.Error != "" || r.RemoteControl == nil {
					t.Fatalf("%s: %+v", action, r)
				}
				return r.RemoteControl
			}
			ask(ActionRemoteOn)
			ask(ActionRemoteOff)
			if status := ask(ActionRemoteWait); status.Reason != harness.RemoteReasonSwitchedOff || p.remote {
				t.Fatalf("waiting after it was switched off: %+v, on %v", status, p.remote)
			}
			ask(ActionRemoteOn)
			if status, err := s.Status(id); err != nil || !status.RemoteOn {
				t.Fatalf("not shown as on: %+v %v", status, err)
			}
			p.exited = &session.Exit{Deadline: atDeadline}
			<-s.sweepExits(t.Context())
			status, err := s.Status(id)
			if err != nil || status.RemoteOn || status.Phase != string(PhaseRetained) || status.Exit == nil ||
				status.Exit.Deadline != atDeadline {
				t.Fatalf("ended: %+v %v", status, err)
			}
			if r := exchange(t, s, Request{Action: ActionRemoteWait, ID: id}); r.Error == "" {
				t.Fatalf("an ended session answered whoever waits: %+v", r)
			}
		})
	}
}

func (p *prunedPlacement) CloseRemote(_ context.Context, execution string) (bool, error) {
	if !p.Runs(execution) {
		return false, nil
	}
	if p.refuse == nil {
		p.remote = false
	}
	return true, p.refuse
}

// A session whose journal can't be used may still have remote control on. Its
// status and the list say so, and remote --off and cancel switch it off from the
// placement's own records, or say what to do where they can't.
func TestRemoteControlOfASessionThatCantBeUsed(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	s.config.Local.Harness, s.stacks[0].config.Harness = harness.NativeClaude, harness.NativeClaude
	p := &prunedPlacement{placementFixture: local}
	s.placements[s.config.Local.Name] = p
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if r := exchange(t, s, Request{Action: ActionRemoteOn, ID: id}); r.Error != "" || !p.remote {
		t.Fatalf("on: %+v", r)
	}
	p.running = []string{id}
	if err := os.WriteFile(filepath.Join(s.config.Directory, "journal", id+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, list := exchange(t, s, Request{Action: ActionStatus, ID: id}), exchange(t, s, Request{Action: ActionSessions})
	if status.Status == nil || !status.Status.RemoteUnknown || len(list.Sessions) != 1 || !list.Sessions[0].RemoteUnknown {
		t.Fatalf("not shown: %+v %+v", status.Status, list.Sessions)
	}
	cancel := Request{Action: ActionCancel, ID: id, OperationID: uuid.NewString()}
	p.refuse = errors.New("no gateway")
	if r := exchange(t, s, Request{Action: ActionRemoteOff, ID: id}); !strings.Contains(r.Error, "no gateway") || !p.remote {
		t.Fatalf("off fails: %+v", r)
	}
	if r := exchange(t, s, cancel); !strings.Contains(r.Error, "may still be on") {
		t.Fatalf("cancel fails: %+v", r)
	}
	p.refuse = nil
	// Only the lost journal could tell whether the command that failed switched it on.
	if r := exchange(t, s, Request{Action: ActionRemoteUndo, ID: id, OperationID: uuid.NewString()}); r.Error == "" || !p.remote {
		t.Fatalf("undo: %+v", r)
	}
	if r := exchange(t, s, Request{Action: ActionRemoteOff, ID: id}); r.Error != "" || r.RemoteControl == nil || p.remote {
		t.Fatalf("off: %+v", r)
	}
	p.remote = true
	if r := exchange(t, s, cancel); !strings.Contains(r.Error, "its remote control is off") || p.remote {
		t.Fatalf("cancel: %+v", r)
	}
	// Nothing of it runs here, so it may be in a cluster.
	p.running = nil
	if r := exchange(t, s, Request{Action: ActionRemoteOff, ID: id}); !strings.Contains(r.Error, "kubectl get agentruns") || !strings.Contains(r.Error, id) {
		t.Fatalf("in a cluster: %+v", r)
	}
}
