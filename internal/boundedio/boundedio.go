// Package boundedio holds command output and response bodies to a byte limit.
// It uses only the standard library, so any binary can import it.
package boundedio

import (
	"bytes"
	"errors"
	"fmt"
)

// ErrExceeded matches output or a body that is longer than its limit.
var ErrExceeded = errors.New("exceeds its byte limit")

// Buffer keeps at most Max bytes written to it. It has no ReadFrom, so
// io.Copy, which exec.Cmd uses for a Stdout or Stderr that is not an
// *os.File, goes through Write. A write past Max fails with ErrExceeded,
// unless Truncate keeps the first Max bytes, for an error message, and
// discards the rest. Either way Exceeded then reports true.
type Buffer struct {
	Max      int64
	Truncate bool

	buffer   bytes.Buffer
	exceeded bool
}

func (b *Buffer) Write(data []byte) (int, error) {
	room := b.Max - int64(b.buffer.Len())
	if int64(len(data)) <= room {
		return b.buffer.Write(data)
	}
	b.exceeded = true
	if !b.Truncate {
		return 0, fmt.Errorf("output %w of %d bytes", ErrExceeded, b.Max)
	}
	_, _ = b.buffer.Write(data[:max(room, 0)])
	return len(data), nil
}

// Bytes returns the bytes kept.
func (b *Buffer) Bytes() []byte { return b.buffer.Bytes() }

// String returns the bytes kept, marked when Truncate discarded the rest.
func (b *Buffer) String() string {
	if b.exceeded && b.Truncate {
		return b.buffer.String() + " [output truncated]"
	}
	return b.buffer.String()
}

// Exceeded reports that more than Max bytes were written. A command whose
// output stopped at the limit may also fail on the closed pipe; a caller
// checks Exceeded first to report the limit as the cause.
func (b *Buffer) Exceeded() bool { return b.exceeded }
