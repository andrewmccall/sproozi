package home

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

// Only a terminal that closes without its person leaving it says so, so that the
// CLI names resume when the agent has ended, and attach when it still runs.
func TestATerminalSaysWhenItClosedByItself(t *testing.T) {
	t.Parallel()
	silent, keys := io.Pipe()
	t.Cleanup(func() { _ = keys.Close() })
	for name, test := range map[string]struct {
		input io.Reader
		ends  bool
		want  error
	}{
		"agent ended": {silent, true, ErrTerminalClosed},
		"detached":    {strings.NewReader("\x1d"), false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			near, far := net.Pipe()
			t.Cleanup(func() { _ = far.Close() })
			go func() {
				_, _ = io.WriteString(far, `{"op":"output","data":"Ynll"}`+"\n")
				if test.ends {
					_ = far.Close()
				}
			}()
			var output bytes.Buffer
			err := AttachStream(t.Context(), controlTestID, "", near, test.input, &output, nil)
			if !errors.Is(err, test.want) || test.ends && output.String() != "bye" {
				t.Fatalf("attachment ended with %v after %q", err, output.String())
			}
		})
	}
}
