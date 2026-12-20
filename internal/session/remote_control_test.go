package session

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// fakeRemote answers as a placement whose gateway is open or not.
type fakeRemote struct {
	open bool
	on   func(context.Context) (harness.RemoteStatus, error)
}

func (f *fakeRemote) Remote(ctx context.Context, _ Launch, _ Incarnation, on bool) (harness.RemoteStatus, error) {
	if !on {
		f.open = false
		return harness.RemoteStatus{State: harness.RemoteOff}, nil
	}
	f.open = true
	status, err := f.on(ctx)
	return status, err
}

func remoteState(state harness.RemoteState) func(context.Context) (harness.RemoteStatus, error) {
	return func(context.Context) (harness.RemoteStatus, error) { return harness.RemoteStatus{State: state}, nil }
}

// The journal says that remote control is on whenever the gateway may serve
// it, and no longer once it doesn't.
func TestTheJournalShowsAnOpenRemoteControl(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	id := start.Source.ExecutionID
	r, err := c.Move(t.Context(), id, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	l, i := r.Active.Launch, r.Active.Incarnation
	shown := func() bool {
		t.Helper()
		r, err := c.Inspect(id)
		if err != nil {
			t.Fatal(err)
		}
		return r.RemoteOn()
	}
	f := &fakeRemote{}
	for name, tc := range map[string]struct {
		answer func(context.Context) (harness.RemoteStatus, error)
		want   bool
	}{
		"on":      {remoteState(harness.RemoteOn), true},
		"sign-in": {remoteState(harness.RemoteSignIn), true},
		"refused": {remoteState(harness.RemoteFailed), false},
		"failed":  {func(context.Context) (harness.RemoteStatus, error) { return harness.RemoteStatus{}, errors.New("lost") }, false},
	} {
		f.on = func(ctx context.Context) (harness.RemoteStatus, error) {
			if !shown() {
				t.Errorf("%s: the gateway was open before the journal said so", name)
			}
			return tc.answer(ctx)
		}
		_, _ = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn)
		if shown() != tc.want {
			t.Errorf("%s: shown %v", name, shown())
		}
		if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOff); err != nil || shown() || f.open {
			t.Fatalf("%s, then off: %v, shown %v, open %v", name, err, shown(), f.open)
		}
	}
	f.on = remoteState(harness.RemoteOn)
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn); err != nil {
		t.Fatal(err)
	}
	if r, err = c.Finalize(t.Context(), id, uuid.NewString()); err != nil || r.RemoteOn() {
		t.Fatalf("stopped: %v, shown %v", err, r.RemoteOn())
	}
	f.open = false
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn); err == nil || f.open {
		t.Fatal("remote control of a stopped session came on")
	}
}

var switchedOff = harness.RemoteStatus{State: harness.RemoteOff, Reason: harness.RemoteReasonSwitchedOff}

// Switching off doesn't wait for a sandbox that is asked to switch on, and ends
// every request to switch on that came before it, also one that waits its turn.
func TestSwitchingOffEndsSwitchingOn(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	l, i := r.Active.Launch, r.Active.Incarnation
	asked := make(chan struct{}, 2)
	f := &fakeRemote{on: func(ctx context.Context) (harness.RemoteStatus, error) {
		asked <- struct{}{}
		<-ctx.Done()
		return harness.RemoteStatus{}, ctx.Err()
	}}
	type answer struct {
		status harness.RemoteStatus
		err    error
	}
	answers := make(chan answer, 2)
	// Past it, a request that nothing ended gives up, and the test fails.
	bounded, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ask := func() {
		status, err := c.SwitchRemote(bounded, f, l, i, RemoteSwitchOn)
		answers <- answer{status, err}
	}
	go ask()
	<-asked
	go ask()
	waiting := func() bool {
		c.remote.mu.Lock()
		defer c.remote.mu.Unlock()
		return len(c.remote.asked[l.ExecutionID]) == 2
	}
	if !testutil.Eventually(10*time.Second, waiting) {
		t.Fatal("the second request doesn't wait")
	}
	begun := time.Now()
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOff); err != nil || time.Since(begun) > 10*time.Second {
		t.Fatalf("off after %s: %v", time.Since(begun), err)
	}
	for range 2 {
		if a := <-answers; a.err != nil || a.status != switchedOff {
			t.Errorf("a request before it: %+v %v", a.status, a.err)
		}
	}
	if len(asked) != 0 || f.open {
		t.Fatalf("it came on after it was switched off: asked %d, open %v", len(asked), f.open)
	}
}

// A request that comes back to ask never switches on what was switched off
// since, but a new one does.
func TestWaitingForRemoteControlNeverSwitchesItOnAgain(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	id := start.Source.ExecutionID
	r, err := c.Move(t.Context(), id, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	l, i := r.Active.Launch, r.Active.Incarnation
	f := &fakeRemote{on: remoteState(harness.RemoteConnecting)}
	order := func(order RemoteOrder, want harness.RemoteStatus, open bool) {
		t.Helper()
		status, err := c.SwitchRemote(t.Context(), f, l, i, order)
		if err != nil || status != want || f.open != open {
			t.Fatalf("%s: %+v, open %v, %v", order, status, f.open, err)
		}
		if r, err := c.Inspect(id); err != nil || r.RemoteOn() != open {
			t.Fatalf("%s: shown %v, %v", order, r.RemoteOn(), err)
		}
	}
	connecting, off := harness.RemoteStatus{State: harness.RemoteConnecting}, harness.RemoteStatus{State: harness.RemoteOff}
	order(RemoteWait, switchedOff, false)
	order(RemoteSwitchOn, connecting, true)
	order(RemoteWait, connecting, true)
	order(RemoteSwitchOff, off, false)
	order(RemoteWait, switchedOff, false)
	order(RemoteWait, switchedOff, false)
	order(RemoteSwitchOn, connecting, true)
	order(RemoteWait, connecting, true)
}

// gatedRemote is a placement's own switch over a gateway that is open or not.
type gatedRemote struct {
	open   bool
	answer harness.NativeControl
}

func (g *gatedRemote) Remote(ctx context.Context, _ Launch, _ Incarnation, on bool) (harness.RemoteStatus, error) {
	if on {
		g.open = true
	}
	return harness.SwitchRemote(ctx, harness.NativeCodex, on, func(_ context.Context, on bool) error {
		g.open = on
		return nil
	}, g.answer)
}

// A request that fails, or whose person goes away as with Ctrl-C to a cluster,
// leaves remote control as it was: on if it was on, so that a connected phone
// stays, and off otherwise.
func TestAFailedRequestLeavesRemoteControlAsItWas(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]bool{"interrupted": true, "no answer": false} {
		for _, order := range []RemoteOrder{RemoteSwitchOn, RemoteWait} {
			for _, before := range []bool{true, false} {
				if order == RemoteWait && !before {
					continue // It asks for nothing that is off.
				}
				t.Run(fmt.Sprintf("%s/%s/on=%v", name, order, before), func(t *testing.T) {
					t.Parallel()
					c, _, _, _, start := setup(t)
					id := start.Source.ExecutionID
					r, err := c.Move(t.Context(), id, uuid.NewString(), testLocal)
					if err != nil {
						t.Fatal(err)
					}
					l, i := r.Active.Launch, r.Active.Incarnation
					g := &gatedRemote{answer: func(context.Context, harness.NativeOp) ([]byte, error) {
						return []byte(`{"op":"remote-on","state":"active","remote":{"state":"connecting"}}`), nil
					}}
					if before {
						if _, err = c.SwitchRemote(t.Context(), g, l, i, RemoteSwitchOn); err != nil || !g.open {
							t.Fatalf("on: open %v, %v", g.open, err)
						}
					}
					ctx, leave := context.WithCancel(t.Context())
					defer leave()
					g.answer = func(ctx context.Context, _ harness.NativeOp) ([]byte, error) {
						if gone {
							leave()
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, errors.New("lost")
					}
					if _, err = c.SwitchRemote(ctx, g, l, i, order); err == nil {
						t.Fatal("the request didn't fail")
					}
					if r, err = c.Inspect(id); err != nil || r.RemoteOn() != before || g.open != before {
						t.Fatalf("shown %v, gateway open %v, want %v: %v", r.RemoteOn(), g.open, before, err)
					}
				})
			}
		}
	}
}
