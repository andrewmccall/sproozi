package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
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
		_, _ = c.SwitchRemote(t.Context(), f, l, i, true)
		if shown() != tc.want {
			t.Errorf("%s: shown %v", name, shown())
		}
		if _, err = c.SwitchRemote(t.Context(), f, l, i, false); err != nil || shown() || f.open {
			t.Fatalf("%s, then off: %v, shown %v, open %v", name, err, shown(), f.open)
		}
	}
	f.on = remoteState(harness.RemoteOn)
	if _, err = c.SwitchRemote(t.Context(), f, l, i, true); err != nil {
		t.Fatal(err)
	}
	if r, err = c.Finalize(t.Context(), id, uuid.NewString()); err != nil || r.RemoteOn() {
		t.Fatalf("stopped: %v, shown %v", err, r.RemoteOn())
	}
	f.open = false
	if _, err = c.SwitchRemote(t.Context(), f, l, i, true); err == nil || f.open {
		t.Fatal("remote control of a stopped session came on")
	}
}

// Switching off doesn't wait for a sandbox that is asked to switch on.
func TestSwitchingOffEndsSwitchingOn(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	l, i := r.Active.Launch, r.Active.Incarnation
	asked := make(chan struct{})
	f := &fakeRemote{on: func(ctx context.Context) (harness.RemoteStatus, error) {
		close(asked)
		<-ctx.Done()
		return harness.RemoteStatus{}, ctx.Err()
	}}
	ended := make(chan error, 1)
	go func() { _, err := c.SwitchRemote(t.Context(), f, l, i, true); ended <- err }()
	<-asked
	begun := time.Now()
	if _, err = c.SwitchRemote(t.Context(), f, l, i, false); err != nil || time.Since(begun) > 10*time.Second {
		t.Fatalf("off after %s: %v", time.Since(begun), err)
	}
	if <-ended == nil || f.open {
		t.Fatalf("it came on after it was switched off: open %v", f.open)
	}
}
