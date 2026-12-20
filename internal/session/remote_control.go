package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// remoteSwitches runs one switch of a session's remote control at a time. One
// that switches it off ends one in progress that switches it on, which may
// wait for the sandbox.
type remoteSwitches struct {
	slots JournalLocks
	mu    sync.Mutex
	// stops end the switching on in progress, by execution.
	stops map[string]context.CancelFunc
}

// remoteSlotPoll is how often switching off looks whether what it ended has
// ended, and remoteNoteWait how long a switch waits for the session's journal.
const (
	remoteSlotPoll = 20 * time.Millisecond
	remoteNoteWait = 5 * time.Second
	// remoteUndoWait bounds switching off what failed to switch on.
	remoteUndoWait = 15 * time.Second
)

// on waits for its turn to switch id's remote control on. The context it
// returns ends when someone switches it off.
func (s *remoteSwitches) on(ctx context.Context, id string) (context.Context, func()) {
	unlock := s.slots.Lock(id)
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stops == nil {
		s.stops = map[string]context.CancelFunc{}
	}
	s.stops[id] = cancel
	return ctx, func() {
		s.mu.Lock()
		delete(s.stops, id)
		s.mu.Unlock()
		cancel()
		unlock()
	}
}

// off ends whatever switches id's remote control on, and takes its place.
func (s *remoteSwitches) off(id string) func() {
	for {
		if unlock, ok := s.slots.TryLock(id); ok {
			return unlock
		}
		s.mu.Lock()
		if stop := s.stops[id]; stop != nil {
			stop()
		}
		s.mu.Unlock()
		time.Sleep(remoteSlotPoll)
	}
}

// SwitchRemote switches the active visit's remote control through controller,
// and keeps in the journal whether the gateway may serve it (Record.RemoteOn).
// The journal says so before the gateway does, and until the gateway is known
// to refuse it again, so a person never misses an open one. A stop, a
// cancellation and the deadline don't wait for it.
func (c *Coordinator) SwitchRemote(ctx context.Context, controller RemoteController, l Launch, i Incarnation, on bool) (harness.RemoteStatus, error) {
	if !on {
		defer c.remote.off(l.ExecutionID)()
		status, err := controller.Remote(ctx, l, i, false)
		if err == nil {
			err = c.settleRemote(l, i)
		}
		return status, err
	}
	ctx, done := c.remote.on(ctx, l.ExecutionID)
	defer done()
	if err := c.noteRemote(l, i, true); err != nil {
		return harness.RemoteStatus{}, err
	}
	status, err := controller.Remote(ctx, l, i, true)
	switch {
	case err == nil && !status.Open():
		err = c.settleRemote(l, i)
	case err != nil:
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
	err := c.noteRemote(l, i, false)
	if errors.Is(err, ErrBusy) || errors.Is(err, errRemoteEnded) {
		return nil
	}
	return err
}

var errRemoteEnded = errors.New("session: the session is not running")

func (c *Coordinator) noteRemote(l Launch, i Incarnation, on bool) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return err
	}
	unlock, err := c.lockJournals([]string{l.ExecutionID}, remoteNoteWait)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := c.load(l.ExecutionID)
	if err != nil {
		return err
	}
	if r.Phase != PhaseActive || r.Active == nil || r.Active.Incarnation != i || !SameLaunch(r.Active.Launch, l) {
		return errRemoteEnded
	}
	if r.Active.Remote == on {
		return nil
	}
	r.Active.Remote = on
	return c.save(r)
}

// RemoteOn reports that the gateway may serve the session's remote control: a
// person switched it on, and it was not switched off since.
func (r Record) RemoteOn() bool {
	return r.Phase == PhaseActive && r.Active != nil && r.Active.Remote
}
