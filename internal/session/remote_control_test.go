package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

const testCommand = "11111111-1111-4111-8111-111111111111"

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
		_, _ = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn, uuid.NewString())
		if shown() != tc.want {
			t.Errorf("%s: shown %v", name, shown())
		}
		if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOff, uuid.NewString()); err != nil || shown() || f.open {
			t.Fatalf("%s, then off: %v, shown %v, open %v", name, err, shown(), f.open)
		}
	}
	f.on = remoteState(harness.RemoteOn)
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if r, err = c.Finalize(t.Context(), id, uuid.NewString()); err != nil || r.RemoteOn() {
		t.Fatalf("stopped: %v, shown %v", err, r.RemoteOn())
	}
	f.open = false
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOn, uuid.NewString()); err == nil || f.open {
		t.Fatal("remote control of a stopped session came on")
	}
}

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
		status, err := c.SwitchRemote(bounded, f, l, i, RemoteSwitchOn, testCommand)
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
	if _, err = c.SwitchRemote(t.Context(), f, l, i, RemoteSwitchOff, testCommand); err != nil || time.Since(begun) > 10*time.Second {
		t.Fatalf("off after %s: %v", time.Since(begun), err)
	}
	for range 2 {
		if a := <-answers; a.err != nil || a.status != remoteSwitchedOff {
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
		status, err := c.SwitchRemote(t.Context(), f, l, i, order, testCommand)
		if err != nil || status != want || f.open != open {
			t.Fatalf("%s: %+v, open %v, %v", order, status, f.open, err)
		}
		if r, err := c.Inspect(id); err != nil || r.RemoteOn() != open {
			t.Fatalf("%s: shown %v, %v", order, r.RemoteOn(), err)
		}
	}
	connecting, off := harness.RemoteStatus{State: harness.RemoteConnecting}, harness.RemoteStatus{State: harness.RemoteOff}
	order(RemoteWait, remoteSwitchedOff, false)
	order(RemoteSwitchOn, connecting, true)
	order(RemoteWait, connecting, true)
	order(RemoteSwitchOff, off, false)
	order(RemoteWait, remoteSwitchedOff, false)
	order(RemoteWait, remoteSwitchedOff, false)
	order(RemoteSwitchOn, connecting, true)
	order(RemoteWait, connecting, true)
}

// stubbornRemote is a placement whose gateway may refuse to close.
type stubbornRemote struct {
	mu     sync.Mutex
	open   bool
	opened int
	closes func(context.Context) error
	on     func(context.Context) (harness.RemoteStatus, error)
}

func (g *stubbornRemote) Remote(ctx context.Context, _ Launch, _ Incarnation, on bool) (harness.RemoteStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if on {
		g.open = true
		g.opened++
		return g.on(ctx)
	}
	if err := errors.Join(ctx.Err(), g.closes(ctx)); err != nil {
		return harness.RemoteStatus{}, err
	}
	g.open = false
	return harness.RemoteStatus{State: harness.RemoteOff}, nil
}

// However a command that switches remote control on ends, it says that it is off
// only when the gateway is closed, its own opening doesn't outlast its failure,
// and what was on before it stays on unless someone switches it off.
func TestAFailedCommandLeavesNoOpeningOfItsOwn(t *testing.T) {
	t.Parallel()
	errStall, errClose := errors.New("no answer"), errors.New("the gateway doesn't answer")
	const on, off, kept = harness.RemoteOn, harness.RemoteOff, harness.RemoteKept
	for name, tc := range map[string]struct {
		connecting, leaves, off, offFails bool
		err                               error
		// answer is what the command learns, and left what RemoteUndo then says,
		// from off and from on. Empty is an error.
		answer, offLeft, onLeft harness.RemoteState
	}{
		"connects, then undone":   {answer: on, offLeft: off, onLeft: kept},
		"connecting, then stalls": {connecting: true, err: errStall, offLeft: off, onLeft: kept},
		"fails":                   {err: errStall, offLeft: off, onLeft: kept},
		"interrupted":             {leaves: true, offLeft: off, onLeft: kept},
		"interrupted later":       {connecting: true, leaves: true, offLeft: off, onLeft: kept},
		"switched off":            {off: true, answer: off, offLeft: off, onLeft: off},
		"switched off later":      {connecting: true, off: true, answer: off, offLeft: off, onLeft: off},
		"switching off fails":     {off: true, offFails: true, offLeft: "", onLeft: kept},
		"it fails later":          {connecting: true, off: true, offFails: true, offLeft: "", onLeft: kept},
	} {
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before=%v", name, before), func(t *testing.T) {
				t.Parallel()
				c, _, _, _, start := setup(t)
				id := start.Source.ExecutionID
				r, err := c.Move(t.Context(), id, uuid.NewString(), testLocal)
				if err != nil {
					t.Fatal(err)
				}
				l, i := r.Active.Launch, r.Active.Incarnation
				g := &stubbornRemote{on: remoteState(on), closes: func(context.Context) error { return nil }}
				if before {
					if _, err = c.SwitchRemote(t.Context(), g, l, i, RemoteSwitchOn, uuid.NewString()); err != nil {
						t.Fatal(err)
					}
				}
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				order := RemoteSwitchOn
				if tc.connecting {
					g.on = remoteState(harness.RemoteConnecting)
					if status, err := c.SwitchRemote(ctx, g, l, i, order, testCommand); err != nil || !status.Open() {
						t.Fatalf("connecting: %+v %v", status, err)
					}
					order = RemoteWait
				}
				if tc.offFails {
					g.closes = func(context.Context) error { return errClose }
				}
				switching := make(chan error, 1)
				g.on = func(ctx context.Context) (harness.RemoteStatus, error) {
					switch {
					case tc.leaves:
						leave()
					case tc.off:
						go func() {
							_, err := c.SwitchRemote(t.Context(), g, l, i, RemoteSwitchOff, uuid.NewString())
							switching <- err
						}()
					case tc.err != nil:
						return harness.RemoteStatus{}, tc.err
					default:
						return harness.RemoteStatus{State: on}, nil
					}
					<-ctx.Done()
					return harness.RemoteStatus{}, ctx.Err()
				}
				status, err := c.SwitchRemote(ctx, g, l, i, order, testCommand)
				if status.State != tc.answer || (err == nil) != (tc.answer != "") {
					t.Errorf("the command learned %+v %v", status, err)
				}
				if tc.off {
					if err := <-switching; (err != nil) != tc.offFails {
						t.Errorf("switching it off: %v", err)
					}
				}
				want := tc.offLeft
				if before {
					want = tc.onLeft
				}
				status, err = c.SwitchRemote(ctx, g, l, i, RemoteUndo, testCommand)
				if status.State != want || (err == nil) != (want != "") {
					t.Errorf("undo: %+v %v, want %q", status, err, want)
				}
				if r, err = c.Inspect(id); err != nil || g.open != (want != off) || r.RemoteOn() != g.open {
					t.Errorf("gateway open %v, shown %v, left %q: %v", g.open, r.RemoteOn(), want, err)
				}
			})
		}
	}
}

// A request whose person went away while it waited its turn opens nothing.
func TestAnAbandonedRequestOpensNothing(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(t.Context())
	leave()
	g := &stubbornRemote{on: remoteState(harness.RemoteOn), closes: func(context.Context) error { return nil }}
	if _, err = c.SwitchRemote(ctx, g, r.Active.Launch, r.Active.Incarnation, RemoteSwitchOn, testCommand); !errors.Is(err, context.Canceled) || g.opened != 0 {
		t.Fatalf("opened %d times: %v", g.opened, err)
	}
	// Nor does one that comes after its command was undone.
	if _, err = c.SwitchRemote(t.Context(), g, r.Active.Launch, r.Active.Incarnation, RemoteSwitchOn, testCommand); err == nil || g.opened != 0 {
		t.Fatalf("after its undo: opened %d times: %v", g.opened, err)
	}
	// Switching off goes on without its caller.
	if _, err = c.SwitchRemote(t.Context(), g, r.Active.Launch, r.Active.Incarnation, RemoteSwitchOn, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err = c.SwitchRemote(ctx, g, r.Active.Launch, r.Active.Incarnation, RemoteSwitchOff, testCommand); err != nil || g.open {
		t.Fatalf("open %v: %v", g.open, err)
	}
}

// Undoing a command that failed doesn't end another command's request, which
// then decides for itself.
func TestUndoingACommandLeavesAnothersRequest(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	l, i := r.Active.Launch, r.Active.Incarnation
	undone := make(chan harness.RemoteStatus, 1)
	g := &stubbornRemote{closes: func(context.Context) error { return nil }}
	g.on = func(ctx context.Context) (harness.RemoteStatus, error) {
		go func() {
			status, _ := c.SwitchRemote(t.Context(), g, l, i, RemoteUndo, testCommand)
			undone <- status
		}()
		noted := func() bool { return c.remote.isUndone(testCommand) }
		if !testutil.Eventually(10*time.Second, noted) {
			return harness.RemoteStatus{}, errors.New("nothing was undone")
		}
		select {
		case <-ctx.Done():
			return harness.RemoteStatus{}, ctx.Err()
		case <-time.After(5 * remoteSlotPoll):
			return harness.RemoteStatus{State: harness.RemoteOn}, nil
		}
	}
	status, err := c.SwitchRemote(t.Context(), g, l, i, RemoteSwitchOn, uuid.NewString())
	if err != nil || status.State != harness.RemoteOn {
		t.Fatalf("the other command: %+v %v", status, err)
	}
	if left := <-undone; left.State != harness.RemoteKept || !g.open {
		t.Fatalf("undo: %+v, open %v", left, g.open)
	}
}

// What another command's person knows to be on stays on when the command that
// switched it on is undone.
func TestUndoingLeavesWhatAnotherCommandSawOn(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	r, err := c.Move(t.Context(), start.Source.ExecutionID, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	g := &stubbornRemote{on: remoteState(harness.RemoteOn), closes: func(context.Context) error { return nil }}
	for _, command := range []string{testCommand, uuid.NewString()} {
		if _, err = c.SwitchRemote(t.Context(), g, r.Active.Launch, r.Active.Incarnation, RemoteSwitchOn, command); err != nil {
			t.Fatal(err)
		}
	}
	left, err := c.SwitchRemote(t.Context(), g, r.Active.Launch, r.Active.Incarnation, RemoteUndo, testCommand)
	if err != nil || left.State != harness.RemoteKept || !g.open {
		t.Fatalf("undo: %+v %v, open %v", left, err, g.open)
	}
}
