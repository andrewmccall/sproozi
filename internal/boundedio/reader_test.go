package boundedio

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReaderAcceptsABodyAtItsLimitAndRefusesOneByteMore(t *testing.T) {
	for _, tc := range []struct {
		size    int
		refused bool
	}{{size: 0}, {size: 63}, {size: 64}, {size: 65, refused: true}, {size: 100000, refused: true}} {
		// One byte at a time and in one read must agree.
		for _, body := range []io.Reader{strings.NewReader(strings.Repeat("x", tc.size)), iotest.OneByteReader(strings.NewReader(strings.Repeat("x", tc.size)))} {
			data, err := io.ReadAll(NewReader(io.NopCloser(body), 64))
			if refused := errors.Is(err, ErrExceeded); refused != tc.refused || err != nil && !refused {
				t.Errorf("%d-byte body with a 64-byte limit: err=%v", tc.size, err)
			}
			if want := min(tc.size, 64); len(data) != want {
				t.Errorf("%d-byte body with a 64-byte limit: passed on %d bytes, want %d", tc.size, len(data), want)
			}
		}
	}
}

func TestReaderNeverEndsCleanlyAfterItsLimit(t *testing.T) {
	r := NewReader(io.NopCloser(strings.NewReader(strings.Repeat("x", 65))), 64)
	if _, err := io.ReadAll(r); !errors.Is(err, ErrExceeded) {
		t.Fatalf("first read past the limit: %v", err)
	}
	if n, err := r.Read(make([]byte, 8)); n != 0 || !errors.Is(err, ErrExceeded) {
		t.Fatalf("a later read returned %d bytes, err=%v", n, err)
	}
}
