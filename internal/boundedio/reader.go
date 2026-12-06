package boundedio

import (
	"fmt"
	"io"
)

// Reader passes on at most a limit of bytes from a body. It reads one byte
// past the limit, so a body of exactly the limit ends as the body does, and a
// longer one yields the bytes up to the limit and then ErrExceeded, never a
// clean end: a reader that parses the whole body refuses it.
type Reader struct {
	body      io.ReadCloser
	remaining int64
	exceeded  bool
}

// NewReader bounds body to limit bytes.
func NewReader(body io.ReadCloser, limit int64) *Reader {
	return &Reader{body: body, remaining: limit}
}

func (r *Reader) Read(p []byte) (int, error) {
	if r.exceeded {
		return 0, fmt.Errorf("body %w", ErrExceeded)
	}
	if int64(len(p)) > r.remaining+1 {
		p = p[:r.remaining+1]
	}
	n, err := r.body.Read(p)
	if int64(n) > r.remaining {
		n, r.remaining, r.exceeded = int(r.remaining), 0, true
		return n, fmt.Errorf("body %w", ErrExceeded)
	}
	r.remaining -= int64(n)
	return n, err
}

// Close closes the body.
func (r *Reader) Close() error { return r.body.Close() }
