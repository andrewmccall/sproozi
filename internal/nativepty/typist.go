//go:build linux || darwin

package nativepty

import (
	"context"
	"errors"
	"io"
	"time"
)

// Typist types the supervisor's own keys into the harness while a person's
// are held back.
type Typist struct {
	supervisor *Supervisor
	// sent is the output offset at the last Send.
	sent uint64
}

// Compose gives type the terminal to itself. Until it returns, an
// attachment's Write answers ErrInputBusy, so its client keeps the keys and
// sends them again; nothing the person types lands between the supervisor's
// keys. type must be short. GateInput does not wait for it: a gated terminal
// refuses the typist's next Send.
func (s *Supervisor) Compose(typing func(*Typist) error) error {
	s.mu.Lock()
	if s.composing {
		s.mu.Unlock()
		return ErrInputBusy
	}
	s.composing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.composing = false
		s.mu.Unlock()
	}()
	// An attachment's write admitted before the flag was set finishes first.
	s.input.Lock()
	s.input.Unlock() //nolint:staticcheck // The empty section is the wait.
	return typing(&Typist{supervisor: s})
}

// PID is the harness's process.
func (t *Typist) PID() int { return t.supervisor.PID() }

// Send writes keys to the harness.
func (t *Typist) Send(keys string) error {
	s := t.supervisor
	s.input.Lock()
	defer s.input.Unlock()
	s.mu.Lock()
	gated, exited := s.gated, s.exited
	t.sent = s.offset
	s.mu.Unlock()
	switch {
	case exited:
		return ErrExited
	case gated:
		return ErrGated
	}
	n, err := writeInput(s.master, []byte(keys))
	if err == nil && n != len(keys) {
		err = io.ErrShortWrite
	}
	return err
}

// Expect waits until shown accepts what the harness printed since the last
// Send, and reports whether it did within wait.
func (t *Typist) Expect(ctx context.Context, wait time.Duration, shown func([]byte) bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	s := t.supervisor
	for {
		s.mu.Lock()
		data, notify, exited := s.since(t.sent), s.notify, s.exited
		s.mu.Unlock()
		if shown(data) {
			return true, nil
		}
		if exited {
			return false, ErrExited
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return false, nil
			}
			return false, ctx.Err()
		case <-notify:
		}
	}
}

// Since copies the output still buffered from offset on, and Offset is where
// the output stands now.
func (s *Supervisor) Since(offset uint64) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.since(offset)
}

// Offset is how many bytes the harness has printed.
func (s *Supervisor) Offset() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offset
}

// since is Since for a caller that holds s.mu.
func (s *Supervisor) since(offset uint64) []byte {
	start := s.offset - uint64(len(s.buffer))
	offset = min(max(offset, start), s.offset)
	return append([]byte(nil), s.buffer[offset-start:]...)
}
