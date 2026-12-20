package placement

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// controlledVisit is an active Claude Code visit of an executor that offers
// remote control or doesn't.
func controlledVisit(t *testing.T, offered bool) (*Placement, *protocolExecutor, session.Launch, session.Incarnation) {
	t.Helper()
	p, _, e, l, data := setupKind(t, harness.NativeClaude)
	p.config.RemoteControl = offered
	l.RemoteName = "repository 0a7c5e1e"
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	return p, e, l, i
}

func remoteIsOn(t *testing.T, p *Placement, l session.Launch) bool {
	t.Helper()
	_, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	return r.Remote
}

func TestRemoteControlSwitchesTheRegistrationAndTheHarness(t *testing.T) {
	t.Parallel()
	p, e, l, i := controlledVisit(t, true)
	link := "https://claude.ai/code/session_Fixture"
	e.remote = &harness.RemoteStatus{State: harness.RemoteOn, Link: link}
	status, err := p.Remote(t.Context(), l, i, true)
	if err != nil || status.Link != link || !remoteIsOn(t, p, l) {
		t.Fatalf("on: %+v %v", status, err)
	}
	if status, err = p.Remote(t.Context(), l, i, false); err != nil || status.State != harness.RemoteOff || remoteIsOn(t, p, l) {
		t.Fatalf("off: %+v %v", status, err)
	}
	// The supervisor knows that its harness doesn't sign in itself.
	unavailable := harness.RemoteUnoffered(harness.RemoteReasonCredential)
	e.remote = &unavailable
	if status, err = p.Remote(t.Context(), l, i, true); err != nil || status != unavailable || remoteIsOn(t, p, l) {
		t.Fatalf("unavailable: %+v %v", status, err)
	}

	e.remote = &harness.RemoteStatus{State: harness.RemoteConnecting}
	if _, err = p.Remote(t.Context(), l, i, true); err != nil || !remoteIsOn(t, p, l) {
		t.Fatal("not switched on", err)
	}
	asked := false
	e.onCommand = func(op string) error {
		if op == string(harness.NativeGate) || op == string(harness.NativeQuiesce) {
			asked = true
			if remoteIsOn(t, p, l) {
				t.Errorf("the stop asked for %s with remote control on", op)
			}
		}
		return nil
	}
	if _, err = p.Stop(t.Context(), l, i); err != nil || !asked {
		t.Fatalf("stop: %v, harness asked %v", err, asked)
	}
}

// Without the administrator's setting a visit has no remote control, whatever
// its launch asks for.
func TestRemoteControlIsOffUnlessTheExecutorOffersIt(t *testing.T) {
	t.Parallel()
	p, e, l, i := controlledVisit(t, false)
	e.onCommand = func(op string) error { t.Errorf("the harness was asked for %s", op); return nil }
	status, err := p.Remote(t.Context(), l, i, true)
	if err != nil || status != harness.RemoteUnoffered(harness.RemoteReasonNotOffered) || remoteIsOn(t, p, l) {
		t.Fatalf("%+v %v", status, err)
	}
	if _, r, err := p.retained(t.Context(), l); err != nil || r.RemoteName != "" {
		t.Fatalf("the registration offers it: %+v %v", r, err)
	}
	// A visit that started before the administrator's change needs a resume.
	p.config.RemoteControl = true
	if status, err = p.Remote(t.Context(), l, i, true); err != nil || status.Reason != harness.RemoteReasonLaunch {
		t.Fatalf("offered later: %+v %v", status, err)
	}
}

// A sandbox whose Pod can't be read can't keep the gateway open.
func TestSwitchingOffWithoutAPodClosesTheGateway(t *testing.T) {
	t.Parallel()
	p, e, l, i := controlledVisit(t, true)
	e.remote = &harness.RemoteStatus{State: harness.RemoteConnecting}
	if _, err := p.Remote(t.Context(), l, i, true); err != nil || !remoteIsOn(t, p, l) {
		t.Fatal("not switched on", err)
	}
	fail := func(obj client.Object) error {
		if _, pod := obj.(*corev1.Pod); pod {
			return errors.New("no answer")
		}
		return nil
	}
	e.kube.(*admissionClient).getErr.Store(&fail)
	if status, err := p.Remote(t.Context(), l, i, false); err != nil || status.State != harness.RemoteOff || remoteIsOn(t, p, l) {
		t.Fatalf("off: %+v %v", status, err)
	}
}

// An executor passes its setting to the gateway with each registration.
func TestPermissionsAreRegistered(t *testing.T) {
	t.Parallel()
	for _, permissions := range [][]harness.Permission{nil, {harness.PermissionAccount}} {
		p, _, _, l, data := setupKind(t, harness.NativeClaude)
		p.config.Permissions = permissions
		if _, err := p.Prepare(t.Context(), l, data); err != nil {
			t.Fatal(err)
		}
		if _, r, err := p.retained(t.Context(), l); err != nil || !slices.Equal(r.Permissions, permissions) {
			t.Fatalf("%q: registered %q, %v", permissions, r.Permissions, err)
		}
	}
}

// The sandbox may never answer. A cancellation goes through meanwhile.
func TestASandboxThatDoesNotAnswerDelaysNoCancellation(t *testing.T) {
	t.Parallel()
	p, e, l, i := controlledVisit(t, true)
	stalled, answer := make(chan struct{}), make(chan struct{})
	e.onCommand = func(op string) error {
		if op == string(harness.NativeRemoteOn) {
			close(stalled)
			<-answer
			return errors.New("lost")
		}
		return nil
	}
	asked := make(chan error, 1)
	go func() { _, err := p.Remote(t.Context(), l, i, true); asked <- err }()
	<-stalled
	ended := make(chan error, 1)
	go func() { _, err := p.Abort(t.Context(), l, i); ended <- err }()
	var err error
	select {
	case err = <-ended:
	case <-time.After(20 * time.Second):
		err = errors.New("the cancellation waited for the sandbox")
	}
	close(answer)
	if <-asked == nil {
		t.Error("remote control came on for a cancelled visit")
	}
	if err != nil || remoteIsOn(t, p, l) {
		t.Fatal(err)
	}
}

// As on Docker, a session under remote control is saved at its deadline and when
// its person quits the agent, and its registration then has it off.
func TestARemoteControlledSessionIsSavedWhenItsAgentEnds(t *testing.T) {
	t.Parallel()
	on := map[harness.NativeKind]*harness.RemoteStatus{
		harness.NativeClaude: {State: harness.RemoteOn, Link: "https://claude.ai/code/session_Fixture"},
		harness.NativeCodex:  {State: harness.RemoteOn},
	}
	for _, kind := range harness.ManagedKinds() {
		if harness.RemoteControlled(kind) == nil {
			continue
		}
		for _, atDeadline := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/deadline=%v", kind, atDeadline), func(t *testing.T) {
				t.Parallel()
				past, report := time.Second, deadlineReport
				if !atDeadline {
					past, report = -30*time.Minute, `{"code":0,"cause":"exited","thread":"`+interrupted.Thread+`"}`
				}
				p, _, l, i := reachEnd(t, interrupted.New(t, kind, fixtureInstruction), false, past, report, on[kind])
				if !remoteIsOn(t, p, l) {
					t.Fatal("not switched on")
				}
				if exited, err := p.Exited(t.Context(), l, i); err != nil || !exited {
					t.Fatalf("exited %v, %v", exited, err)
				}
				stopped, err := p.Stop(t.Context(), l, i)
				if err != nil || stopped.Exit == nil || stopped.Exit.Lost != "" || stopped.Exit.Deadline != atDeadline ||
					remoteIsOn(t, p, l) {
					t.Fatalf("exit %+v, on %v, %v", stopped.Exit, remoteIsOn(t, p, l), err)
				}
				interrupted.CheckCheckpoint(t, stopped.Checkpoint, "after", true)
			})
		}
	}
}
