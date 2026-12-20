package docker

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/google/uuid"
)

// remoteFixture is an active first Claude Code visit with its own sign-in.
func remoteFixture(t *testing.T, change func(*PlacementConfig, *session.Launch)) (*Placement, *fakeDocker, *fakeAuthority, session.Launch, session.Incarnation) {
	t.Helper()
	f := newFakeDocker()
	p, a, l, i := remoteFixtureOn(t, f, change)
	return p, f, a, l, i
}

func remoteFixtureOn(t *testing.T, f *fakeDocker, change func(*PlacementConfig, *session.Launch)) (*Placement, *fakeAuthority, session.Launch, session.Incarnation) {
	t.Helper()
	a := &fakeAuthority{engine: f}
	c := fixtureConfig()
	c.Harness, c.SignIn = harness.NativeClaude, true
	l := fixtureLaunch(t, fixtureArtifact(t))
	l.Harness, l.ThreadID, l.CheckpointDigest, l.RemoteName = harness.NativeClaude, "", "", "repository 0a7c5e1e"
	change(&c, &l)
	p := openFixtureWith(t, testutil.PrivateDir(t), f, a, c)
	i, err := p.Prepare(t.Context(), l, []byte("workspace-continuity"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Remote(t.Context(), l, i, true); err == nil {
		t.Fatal("a visit that isn't active was switched on")
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	return p, a, l, i
}

func TestRemoteControlSwitchesTheGatewayAndTheHarness(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := remoteFixture(t, func(*PlacementConfig, *session.Launch) {})
	link := "https://claude.ai/code/session_Fixture"
	f.remote = &harness.RemoteStatus{State: harness.RemoteOn, Link: link}
	status, err := p.Remote(t.Context(), l, i, true)
	if err != nil || status.State != harness.RemoteOn || status.Link != link || !a.remote {
		t.Fatalf("on: %+v, gateway %v, %v", status, a.remote, err)
	}
	// The sandbox writes the status, so any other address is refused. The
	// coordinator then closes the gateway, unless it was open before.
	f.remote = &harness.RemoteStatus{State: harness.RemoteOn, Link: "https://claude.ai.example/code/session_Fixture"}
	if _, err = p.Remote(t.Context(), l, i, true); err == nil {
		t.Fatal("a foreign address was accepted")
	}
	// Off doesn't depend on what the sandbox answers.
	f.remote = nil
	if status, err = p.Remote(t.Context(), l, i, false); err != nil || status.State != harness.RemoteOff || a.remote {
		t.Fatalf("off: %+v, gateway %v, %v", status, a.remote, err)
	}
}

// A stop refuses the vendor's requests before it asks the harness to finish
// its turn, so no later prompt can arrive.
func TestStopSwitchesRemoteControlOffFirst(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := remoteFixture(t, func(*PlacementConfig, *session.Launch) {})
	f.failCapture = true
	a.remote = true
	turn := make(chan struct{})
	f.quiesceStarted, f.completeTurn = make(chan struct{}), turn
	stopped := make(chan error, 1)
	go func() { _, err := p.Stop(t.Context(), l, i); stopped <- err }()
	<-f.quiesceStarted
	on := a.remote
	close(turn)
	<-stopped
	if on {
		t.Fatal("the stop waited for the turn with remote control on")
	}
}

// Codex gives its vendor the sandbox's host name, so a Codex launched for
// remote control has one that names its repository. No other launch does.
func TestOnlyACodexLaunchedForRemoteControlNamesItsHost(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{"codex repository 0a7c5e1e": "repository-0a7c5e1e", "codex ": "",
		"claude-code repository 0a7c5e1e": ""} {
		kind, remote, _ := strings.Cut(name, " ")
		_, f, _, _, _ := remoteFixture(t, func(c *PlacementConfig, l *session.Launch) {
			c.Harness, l.Harness, l.RemoteName = harness.NativeKind(kind), harness.NativeKind(kind), remote
		})
		named := 0
		for _, call := range f.calls {
			if !strings.Contains(call, "--hostname ") {
				continue
			}
			if named++; !strings.HasPrefix(call, createCommand) || !strings.Contains(call, "--hostname "+want+" ") ||
				!strings.Contains(call, "NET_ADMIN") {
				t.Errorf("%s: %s", name, call)
			}
		}
		if (named == 1) != (want != "") || named > 1 {
			t.Errorf("%s: %d containers have a host name", name, named)
		}
	}
}

func TestRemoteControlIsRefusedWithItsReason(t *testing.T) {
	t.Parallel()
	for want, change := range map[harness.RemoteReason]func(*PlacementConfig, *session.Launch){
		harness.RemoteReasonHarness: func(c *PlacementConfig, l *session.Launch) {
			c.Harness, l.Harness = harness.NativeCopilot, harness.NativeCopilot
		},
		harness.RemoteReasonCredential: func(c *PlacementConfig, _ *session.Launch) { c.SignIn = false },
		harness.RemoteReasonLaunch:     func(_ *PlacementConfig, l *session.Launch) { l.RemoteName = "" },
	} {
		t.Run(string(want), func(t *testing.T) {
			t.Parallel()
			p, f, a, l, i := remoteFixture(t, change)
			status, err := p.Remote(t.Context(), l, i, true)
			if err != nil || status != harness.RemoteUnoffered(want) || a.remote {
				t.Fatalf("%+v, gateway %v, %v", status, a.remote, err)
			}
			if slices.ContainsFunc(f.calls, func(call string) bool { return strings.Contains(call, "remote-on") }) {
				t.Fatal("the harness was asked")
			}
		})
	}
}

// A sandbox that no longer verifies can't keep the gateway open.
func TestSwitchingOffABrokenSandboxClosesTheGateway(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := remoteFixture(t, func(*PlacementConfig, *session.Launch) {})
	a.remote = true
	for id := range f.containers {
		delete(f.containers, id)
	}
	if status, err := p.Remote(t.Context(), l, i, false); err != nil || status.State != harness.RemoteOff || a.remote {
		t.Fatalf("off: %+v, gateway %v, %v", status, a.remote, err)
	}
}

// Without the session's journal, the placement finds the visit in its own records.
func TestCloseRemoteGoesByTheExecution(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := remoteFixture(t, func(*PlacementConfig, *session.Launch) {})
	f.remote = &harness.RemoteStatus{State: harness.RemoteOn, Link: "https://claude.ai/code/session_Fixture"}
	if _, err := p.Remote(t.Context(), l, i, true); err != nil || !a.remote {
		t.Fatalf("on: %v", err)
	}
	if found, err := p.CloseRemote(t.Context(), "11111111-1111-4111-8111-111111111111"); found || err != nil || !a.remote {
		t.Fatalf("another execution: %v %v", found, err)
	}
	if found, err := p.CloseRemote(t.Context(), l.ExecutionID); !found || err != nil || a.remote {
		t.Fatalf("found %v, gateway %v: %v", found, a.remote, err)
	}
}

// The sandbox may never answer. A cancellation goes through meanwhile.
func TestASandboxThatDoesNotAnswerDelaysNoCancellation(t *testing.T) {
	t.Parallel()
	p, f, a, l, i := remoteFixture(t, func(*PlacementConfig, *session.Launch) {})
	f.stalled = make(chan struct{})
	ctx, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	asked := make(chan error, 1)
	go func() { _, err := p.Remote(ctx, l, i, true); asked <- err }()
	<-f.stalled
	if !a.remote {
		t.Fatal("the harness was asked before the gateway was open")
	}
	ended := make(chan error, 1)
	go func() { _, err := p.Abort(t.Context(), l, i); ended <- err }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancellation waited for the sandbox")
	}
	giveUp()
	if <-asked == nil {
		t.Fatal("remote control came on for a cancelled visit")
	}
}

// The release before refuses a launch with a name for remote control, and
// sessions go on in its agent image after an update of the command line.
func TestAnAgentImageFromBeforeRemoteControlRunsTheSession(t *testing.T) {
	t.Parallel()
	for _, kind := range []harness.NativeKind{harness.NativeClaude, harness.NativeCodex} {
		f := newFakeDocker()
		f.v032 = true
		p, a, l, i := remoteFixtureOn(t, f, func(c *PlacementConfig, l *session.Launch) { c.Harness, l.Harness = kind, kind })
		status, err := p.Remote(t.Context(), l, i, true)
		if err != nil || status != harness.RemoteUnoffered(harness.RemoteReasonImage) || a.remote {
			t.Fatalf("%s: %+v, gateway %v, %v", kind, status, a.remote, err)
		}
	}
}

// A session under remote control is saved at its deadline and when its person
// quits the agent, in the middle of a turn too. The gateway and the journal then
// have remote control off, and nobody who waits for it switches it on again.
func TestARemoteControlledSessionIsSavedWhenItsAgentEnds(t *testing.T) {
	t.Parallel()
	on := map[harness.NativeKind]harness.RemoteStatus{
		harness.NativeClaude: {State: harness.RemoteOn, Link: "https://claude.ai/code/session_Fixture"},
		harness.NativeCodex:  {State: harness.RemoteOn},
	}
	for _, kind := range harness.ManagedKinds() {
		if harness.RemoteControlled(kind) == nil {
			continue
		}
		for end, report := range map[string]string{"deadline": deadlineReport,
			"quit": `{"code":0,"cause":"exited","thread":"` + interrupted.Thread + `"}`} {
			t.Run(string(kind)+"/"+end, func(t *testing.T) {
				t.Parallel()
				s := interrupted.New(t, kind, fixtureInstructions)
				f := newFakeDocker()
				status := on[kind]
				f.helper, f.remote = sandboxHelper(t, s), &status
				a, cfg := &fakeAuthority{engine: f}, fixtureConfig()
				cfg.Harness, cfg.SignIn = kind, true
				p := openFixtureWith(t, testutil.PrivateDir(t), f, a, cfg)
				l := fixtureLaunch(t, fixtureArtifact(t))
				l.Harness, l.InstructionDigest, l.RemoteName = kind, cfg.InstructionDigest, "repository 0a7c5e1e"
				l.ThreadID, l.CheckpointDigest = interrupted.Thread, sha(string(s.Start))
				clock, past := deadlineClock(l)
				p.now = clock
				c, err := session.Open(testutil.PrivateDir(t), map[string]session.Placement{l.Placement: p}, 8<<20,
					session.WithClock(clock))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				if _, err = c.Create(l, s.Start, ""); err != nil {
					t.Fatal(err)
				}
				r, err := c.Recover(t.Context(), l.ExecutionID)
				if err != nil || r.Phase != session.PhaseActive {
					t.Fatalf("start: %s %v", r.Phase, err)
				}
				active := *r.Active
				if _, err = c.SwitchRemote(t.Context(), p, active.Launch, active.Incarnation, session.RemoteSwitchOn, ""); err != nil {
					t.Fatal(err)
				}
				if r, err = c.Inspect(l.ExecutionID); err != nil || !r.RemoteOn() || !a.remote {
					t.Fatalf("on: shown %v, gateway %v, %v", r.RemoteOn(), a.remote, err)
				}

				agent := f.containers[active.Incarnation.ResourceUID]
				agent.State.Running, agent.State.Pid, agent.State.Status = false, 0, exitedStatus
				agent.logs = []byte(harness.NativeExitReportPrefix + report + "\n")
				if end == "deadline" {
					past()
				}
				if exited, err := p.Exited(t.Context(), active.Launch, active.Incarnation); err != nil || !exited {
					t.Fatalf("exited %v, %v", exited, err)
				}
				if r, err = c.Finalize(t.Context(), l.ExecutionID, uuid.NewString()); err != nil || r.RemoteOn() || a.remote {
					t.Fatalf("ended: shown %v, gateway %v, %v", r.RemoteOn(), a.remote, err)
				}
				exit := r.Visits[len(r.Visits)-1].Exit
				if exit == nil || exit.Lost != "" || exit.Deadline != (end == "deadline") {
					t.Fatalf("exit %+v", exit)
				}
				saved, err := c.CheckpointCopy(r.Checkpoint.Metadata.SHA256)
				if err != nil {
					t.Fatal(err)
				}
				interrupted.CheckCheckpoint(t, saved, "after", true)
				if _, err = c.SwitchRemote(t.Context(), p, active.Launch, active.Incarnation, session.RemoteWait, ""); a.remote {
					t.Fatalf("waiting for it opened the gateway: %v", err)
				}
			})
		}
	}
}
