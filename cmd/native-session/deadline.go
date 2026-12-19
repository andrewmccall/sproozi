package main

import (
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
)

// The execution's deadline has one owner in the supervisor: s.deadline, set
// once from the launch contract, or none (ADR 0056), and read only through
// these methods. When it passes, the supervisor raises one event, deadline,
// through expire: from watchDeadline, which serve runs, or from a stop that
// finds it passed first. The harness's terminal is given no deadline of its
// own.

// until is the execution's deadline.
func (s *server) until() deadline.Deadline { return deadline.At(s.deadline) }

// pastDeadline reports, by the wall clock, that the deadline has passed.
// Without one it never has.
func (s *server) pastDeadline() bool { return s.until().Passed(time.Now()) }

// watchDeadline raises the deadline when the wall clock reaches it, unless
// the supervisor concludes first.
func (s *server) watchDeadline() {
	select {
	case <-s.until().Done(s.done):
		s.expire()
	case <-s.done:
	}
}

// expire raises the deadline event once, stopping the harness with the cause
// deadline, and reports whether it did. A harness that already ended by
// itself, before anything forced it, keeps that exit as its own (ADR 0038):
// the deadline is not raised and the exit watcher settles the exit. A caller
// that finds the deadline being raised waits until that stop has finished.
func (s *server) expire() bool {
	s.expired.Do(func() {
		if s.endedByItself() {
			return
		}
		s.noteOpen()
		s.stop(evDeadline)
		s.deadlineRaised = true
	})
	return s.deadlineRaised
}

// endedByItself reports a harness that has exited while nothing was forcing
// or finishing it, so its exit is its own.
func (s *server) endedByItself() bool {
	s.mu.Lock()
	n, p := s.native, s.life.phase
	s.mu.Unlock()
	if n == nil || (p != phaseActive && p != phaseGated) {
		return false
	}
	select {
	case <-n.Done():
		return true
	default:
		return false
	}
}

// terminate stops the harness for a signal. One that comes after the deadline,
// before watchDeadline's next look at the clock, is the deadline's: the host
// stops a late sandbox itself.
func (s *server) terminate() {
	if !s.expireIfPassed() {
		s.noteOpen()
		s.stop(evTerminate)
	}
}

// noteWait bounds what may come between the deadline and the kill. The agent
// writes what is read there, so however much that is, it can't put off its end.
const noteWait = 250 * time.Millisecond

// noteOpen records, just before the kill, what only a running harness shows of
// the conversation open in it.
func (s *server) noteOpen() {
	s.mu.Lock()
	n, task := s.native, s.config.Task
	s.mu.Unlock()
	if adapter, err := adapterFor(s.config.Harness); err == nil && adapter.note != nil && n != nil && task == "" {
		if open, ok := within(noteWait, func() map[string]bool { return adapter.note(n.PID()) }); ok {
			s.mu.Lock()
			s.copilotOpen = open
			s.mu.Unlock()
		}
	}
}

// openWait bounds the lookup of the open conversation after the harness ended.
// A process that left its group runs until the supervisor exits.
var openWait = 10 * time.Second

// openAtEnd is the conversation that was open when the harness ended, or none if
// there was nothing to save. known is false when that can't be told.
func (s *server) openAtEnd() (thread string, known bool) {
	adapter, err := adapterFor(s.config.Harness)
	if err != nil {
		return "", false
	}
	type conversation struct {
		thread string
		known  bool
	}
	found, ok := within(openWait, func() conversation {
		thread, known := adapter.open(s)
		return conversation{thread, known}
	})
	return found.thread, ok && found.known
}

// within is what find returns, if it does in that time. One that takes longer
// is left behind.
func within[T any](wait time.Duration, find func() T) (found T, ok bool) {
	result := make(chan T, 1)
	go func() { result <- find() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case found = <-result:
		return found, true
	case <-timer.C:
		return found, false
	}
}

// expireIfPassed raises the deadline if it has passed, and reports whether
// it did.
func (s *server) expireIfPassed() bool { return s.pastDeadline() && s.expire() }
