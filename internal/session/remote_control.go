package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// RemoteOrder is what a person asks of a session's remote control, by the name
// that requests for it have.
type RemoteOrder string

const (
	RemoteSwitchOn RemoteOrder = "remote-on"
	// RemoteWait asks again after RemoteSwitchOn where it stands. It never
	// switches on what was switched off since.
	RemoteWait      RemoteOrder = "remote-wait"
	RemoteSwitchOff RemoteOrder = "remote-off"
)

// remoteSwitches runs one switch of a session's remote control at a time. One
// that switches it off ends every one before it that switches it on, whether
// that waits for the sandbox or for its turn.
type remoteSwitches struct {
	slots JournalLocks
	mu    sync.Mutex
	// asked are the requests to switch on that have not ended, by execution.
	asked map[string]map[*remoteAsk]struct{}
}

type remoteAsk struct{ end context.CancelCauseFunc }

var errRemoteSwitchedOff = errors.New("session: remote control was switched off")

// remoteSlotPoll is how often switching off looks whether what it ended has
// ended, and remoteNoteWait how long a switch waits for the session's journal.
const (
	remoteSlotPoll = 20 * time.Millisecond
	remoteNoteWait = 5 * time.Second
	// remoteUndoWait bounds switching off what failed to switch on.
	remoteUndoWait = 15 * time.Second
)

// on waits for its turn to switch id's remote control on. The context it
// returns ends with errRemoteSwitchedOff when someone switches it off.
func (s *remoteSwitches) on(ctx context.Context, id string) (context.Context, func()) {
	ctx, end := context.WithCancelCause(ctx)
	ask := &remoteAsk{end}
	s.mu.Lock()
	if s.asked == nil {
		s.asked = map[string]map[*remoteAsk]struct{}{}
	}
	if s.asked[id] == nil {
		s.asked[id] = map[*remoteAsk]struct{}{}
	}
	s.asked[id][ask] = struct{}{}
	s.mu.Unlock()
	unlock := s.slots.Lock(id)
	return ctx, func() {
		s.mu.Lock()
		if delete(s.asked[id], ask); len(s.asked[id]) == 0 {
			delete(s.asked, id)
		}
		s.mu.Unlock()
		end(nil)
		unlock()
	}
}

// off ends whatever switches id's remote control on, and takes its place.
func (s *remoteSwitches) off(id string) func() {
	for {
		s.mu.Lock()
		for ask := range s.asked[id] {
			ask.end(errRemoteSwitchedOff)
		}
		s.mu.Unlock()
		if unlock, ok := s.slots.TryLock(id); ok {
			return unlock
		}
		time.Sleep(remoteSlotPoll)
	}
}

// SwitchRemote switches the active visit's remote control through controller,
// and keeps in the journal whether the gateway may serve it (Record.RemoteOn).
// The journal says so before the gateway does, and until the gateway is known
// to refuse it again, so a person never misses an open one. A stop, a
// cancellation and the deadline don't wait for it. Switching it off wins over
// every request before it, also one that comes back to ask (RemoteWait). A
// request that fails leaves what was on before as it was.
func (c *Coordinator) SwitchRemote(ctx context.Context, controller RemoteController, l Launch, i Incarnation, order RemoteOrder) (harness.RemoteStatus, error) {
	if order == RemoteSwitchOff {
		defer c.remote.off(l.ExecutionID)()
		status, err := controller.Remote(ctx, l, i, false)
		if err == nil {
			err = c.settleRemote(l, i)
		}
		return status, err
	}
	ctx, done := c.remote.on(ctx, l.ExecutionID)
	defer done()
	switchedOff := harness.RemoteStatus{State: harness.RemoteOff, Reason: harness.RemoteReasonSwitchedOff}
	if errors.Is(context.Cause(ctx), errRemoteSwitchedOff) {
		return switchedOff, nil
	}
	if order == RemoteWait {
		r, err := c.Inspect(l.ExecutionID)
		if err != nil {
			return harness.RemoteStatus{}, err
		}
		if !r.RemoteOn() || r.Active.Incarnation != i {
			return switchedOff, nil
		}
	}
	before, err := c.noteRemote(l, i, true)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	status, err := controller.Remote(ctx, l, i, true)
	if errors.Is(context.Cause(ctx), errRemoteSwitchedOff) {
		// Whoever switched it off waits for this to end, and then closes it.
		return switchedOff, nil
	}
	switch {
	case err == nil && !status.Open():
		err = c.settleRemote(l, i)
	case err != nil && !before:
		// The request may have failed on either side of opening the gateway.
		off, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteUndoWait)
		defer cancel()
		if _, failed := controller.Remote(off, l, i, false); failed == nil {
			err = errors.Join(err, c.settleRemote(l, i))
		}
	}
	return status, err
}

// settleRemote notes that remote control is off. A visit that has ended or is
// being stopped needs no note, because its remote control ended with it.
func (c *Coordinator) settleRemote(l Launch, i Incarnation) error {
	_, err := c.noteRemote(l, i, false)
	if errors.Is(err, ErrBusy) || errors.Is(err, errRemoteEnded) {
		return nil
	}
	return err
}

var errRemoteEnded = errors.New("session: the session is not running")

func (c *Coordinator) noteRemote(l Launch, i Incarnation, on bool) (before bool, err error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return false, err
	}
	unlock, err := c.lockJournals([]string{l.ExecutionID}, remoteNoteWait)
	if err != nil {
		return false, err
	}
	defer unlock()
	r, err := c.load(l.ExecutionID)
	if err != nil {
		return false, err
	}
	if r.Phase != PhaseActive || r.Active == nil || r.Active.Incarnation != i || !SameLaunch(r.Active.Launch, l) {
		return false, errRemoteEnded
	}
	if before = r.Active.Remote; before == on {
		return before, nil
	}
	r.Active.Remote = on
	return before, c.save(r)
}

// RemoteOn reports that the gateway may serve the session's remote control: a
// person switched it on, and it was not switched off since.
func (r Record) RemoteOn() bool {
	return r.Phase == PhaseActive && r.Active != nil && r.Active.Remote
}
