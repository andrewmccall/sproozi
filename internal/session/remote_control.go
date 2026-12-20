package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/google/uuid"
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
	// RemoteUndo ends a command that failed: it switches off what that command
	// switched on, and answers harness.RemoteKept for what was on before it.
	RemoteUndo RemoteOrder = "remote-undo"
)

// Closes reports that the order may only switch remote control off.
func (o RemoteOrder) Closes() bool { return o == RemoteSwitchOff || o == RemoteUndo }

// Bound is the context to carry out o with. An order that closes the gateway
// goes on when whoever asked has gone.
func (o RemoteOrder) Bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if !o.Closes() {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), remoteCloseWait)
}

// remoteSwitches runs one switch of a session's remote control at a time. One
// that switches it off ends every one before it that switches it on, whether
// that waits for the sandbox or for its turn.
type remoteSwitches struct {
	slots JournalLocks
	mu    sync.Mutex
	// asked are the requests to switch on that have not ended, by execution.
	asked map[string]map[*remoteAsk]struct{}
	// undone are the commands that failed, by when. A request of one that is
	// still on its way here then switches nothing on.
	undone map[string]time.Time
}

type remoteAsk struct {
	command string
	end     context.CancelCauseFunc
}

// remoteClosing is why a request to switch on ended: someone switches it off.
// Once done is closed, err says whether the gateway is known to be closed.
type remoteClosing struct {
	done chan struct{}
	err  error
}

func (*remoteClosing) Error() string { return "session: remote control is being switched off" }

// remoteSlotPoll is how often switching off looks whether what it ended has
// ended, remoteNoteWait how long a switch waits for the session's journal, and
// remoteCloseWait how long switching off may take once it is its turn.
const (
	remoteSlotPoll  = 20 * time.Millisecond
	remoteNoteWait  = 5 * time.Second
	remoteCloseWait = 20 * time.Second
	// remoteUndoneKept is longer than any request takes to get its turn.
	remoteUndoneKept = time.Hour
)

// on waits for its turn to switch id's remote control on for command. The
// context it returns ends with a *remoteClosing when someone switches it off.
func (s *remoteSwitches) on(ctx context.Context, id, command string) (context.Context, func()) {
	ctx, end := context.WithCancelCause(ctx)
	ask := &remoteAsk{command, end}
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

// undo notes that command has failed.
func (s *remoteSwitches) undo(command string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.undone == nil {
		s.undone = map[string]time.Time{}
	}
	maps.DeleteFunc(s.undone, func(_ string, at time.Time) bool { return time.Since(at) > remoteUndoneKept })
	s.undone[command] = time.Now()
}

func (s *remoteSwitches) isUndone(command string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.undone[command]
	return ok
}

// off ends whatever switches id's remote control on, or only what command
// asked, and takes its place. The function it returns tells them how it went.
func (s *remoteSwitches) off(id, command string) func(error) {
	closing := &remoteClosing{done: make(chan struct{})}
	for {
		s.mu.Lock()
		for ask := range s.asked[id] {
			if command == "" || ask.command == command {
				ask.end(closing)
			}
		}
		s.mu.Unlock()
		if unlock, ok := s.slots.TryLock(id); ok {
			return func(err error) {
				closing.err = err
				close(closing.done)
				unlock()
			}
		}
		time.Sleep(remoteSlotPoll)
	}
}

// SwitchRemote carries out order on the active visit's remote control through
// controller, for the person's command, which has the same ID in each of its
// requests. The journal says whether the gateway may serve it (Record.RemoteOn),
// before the gateway does and until the gateway is known to refuse it again, so
// a person never misses an open one. A stop, a cancellation and the deadline
// don't wait for it. Switching it off wins over every request before it, also
// one that comes back to ask (RemoteWait).
//
// The command that switched it on owns that until another one learns that it is
// on: an error switches it off again, also one of a later RemoteWait. What was on
// before stays on. An answer that says it is off means that the gateway is known
// to refuse it; after an error, RemoteUndo tells.
func (c *Coordinator) SwitchRemote(ctx context.Context, controller RemoteController, l Launch, i Incarnation, order RemoteOrder,
	command string) (status harness.RemoteStatus, err error) {
	if command == "" {
		command = uuid.NewString()
	}
	if order.Closes() {
		only := ""
		if order == RemoteUndo {
			only = command
			c.remote.undo(command)
		}
		closed := c.remote.off(l.ExecutionID, only)
		defer func() { closed(err) }()
		if order == RemoteUndo {
			if owned, err := c.ownsRemote(l, i, command); err != nil || !owned.Open() {
				return owned, err
			}
		}
		ctx, cancel := order.Bound(ctx)
		defer cancel()
		if status, err = controller.Remote(ctx, l, i, false); err == nil {
			err = c.settleRemote(l, i)
		}
		return status, err
	}
	asked, done := c.remote.on(ctx, l.ExecutionID, command)
	status, err = c.askRemote(asked, controller, l, i, order, command)
	closing, ended := errors.AsType[*remoteClosing](context.Cause(asked))
	done()
	if ended {
		// Whoever switches it off waited for this request to end.
		select {
		case <-ctx.Done():
			return harness.RemoteStatus{}, ctx.Err()
		case <-closing.done:
		}
		if closing.err == nil {
			return remoteSwitchedOff, nil
		}
		err = fmt.Errorf("session: remote control couldn't be switched off: %w", closing.err)
	}
	if err != nil {
		_, failed := c.SwitchRemote(ctx, controller, l, i, RemoteUndo, command)
		return harness.RemoteStatus{}, errors.Join(err, failed)
	}
	return status, nil
}

var remoteSwitchedOff = harness.RemoteStatus{State: harness.RemoteOff, Reason: harness.RemoteReasonSwitchedOff}

// askRemote asks to switch remote control on, or only where it stands, in its turn.
func (c *Coordinator) askRemote(ctx context.Context, controller RemoteController, l Launch, i Incarnation, order RemoteOrder,
	command string) (harness.RemoteStatus, error) {
	if err := ctx.Err(); err != nil {
		return harness.RemoteStatus{}, err
	}
	if c.remote.isUndone(command) {
		return harness.RemoteStatus{}, errors.New("session: the command that asks for remote control has ended")
	}
	if order == RemoteWait {
		r, err := c.Inspect(l.ExecutionID)
		if err != nil {
			return harness.RemoteStatus{}, err
		}
		if r.Phase != PhaseActive || r.Active == nil || r.Active.Incarnation != i {
			return harness.RemoteStatus{}, errRemoteEnded
		}
		if !r.Active.Remote {
			return remoteSwitchedOff, nil
		}
	}
	if err := c.noteRemote(l, i, func(v *Visit) {
		if !v.Remote {
			v.Remote, v.RemoteCommand = true, command
		}
	}); err != nil {
		return harness.RemoteStatus{}, err
	}
	status, err := controller.Remote(ctx, l, i, true)
	switch {
	case err != nil:
		return status, err
	case !status.Open():
		return status, c.settleRemote(l, i)
	case status.State == harness.RemoteOn:
		// Another command's person now knows that it is on, so the failure of the
		// one that switched it on leaves it.
		return status, unlessEnded(c.noteRemote(l, i, func(v *Visit) {
			if v.RemoteCommand != command {
				v.RemoteCommand = ""
			}
		}))
	}
	return status, nil
}

// ownsRemote says what command left: RemoteConnecting for what it switched on
// and must switch off again, RemoteKept for what was on before it, or RemoteOff.
func (c *Coordinator) ownsRemote(l Launch, i Incarnation, command string) (harness.RemoteStatus, error) {
	r, err := c.Inspect(l.ExecutionID)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	switch {
	case r.Active == nil || r.Active.Incarnation != i || !r.Active.Remote:
		return harness.RemoteStatus{State: harness.RemoteOff}, nil
	case r.Phase != PhaseActive:
		return harness.RemoteStatus{}, errors.New("session: the session is being stopped")
	case r.Active.RemoteCommand != command:
		return harness.RemoteStatus{State: harness.RemoteKept}, nil
	}
	return harness.RemoteStatus{State: harness.RemoteConnecting}, nil
}

// settleRemote notes that remote control is off.
func (c *Coordinator) settleRemote(l Launch, i Incarnation) error {
	return unlessEnded(c.noteRemote(l, i, func(v *Visit) { v.Remote, v.RemoteCommand = false, "" }))
}

// unlessEnded drops the error of a note about a visit that has ended or is being
// stopped, which needs none: its remote control ends with it.
func unlessEnded(err error) error {
	if errors.Is(err, ErrBusy) || errors.Is(err, errRemoteEnded) {
		return nil
	}
	return err
}

var errRemoteEnded = errors.New("session: the session is not running")

func (c *Coordinator) noteRemote(l Launch, i Incarnation, change func(*Visit)) error {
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
	on, command := r.Active.Remote, r.Active.RemoteCommand
	if change(r.Active); r.Active.Remote == on && r.Active.RemoteCommand == command {
		return nil
	}
	return c.save(r)
}

// RemoteOn reports that the gateway may serve the session's remote control: a
// person switched it on, and it was not switched off since.
func (r Record) RemoteOn() bool {
	return r.Phase == PhaseActive && r.Active != nil && r.Active.Remote
}
