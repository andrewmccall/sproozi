package boundedio

import (
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

const large = 200000

// A reader without WriteTo makes io.Copy use the writer's ReadFrom, if it has
// one, instead of Write.
func copyInto(b *Buffer) error {
	_, err := io.Copy(b, struct{ io.Reader }{strings.NewReader(strings.Repeat("x", large))})
	return err
}

func TestBufferHoldsItsLimitThroughCopy(t *testing.T) {
	out := &Buffer{Max: 1024}
	if err := copyInto(out); !errors.Is(err, ErrExceeded) || !out.Exceeded() || len(out.Bytes()) > 1024 {
		t.Fatalf("err=%v exceeded=%v kept=%d", err, out.Exceeded(), len(out.Bytes()))
	}
	errout := &Buffer{Max: 1024, Truncate: true}
	if err := copyInto(errout); err != nil || !errout.Exceeded() {
		t.Fatalf("err=%v exceeded=%v", err, errout.Exceeded())
	}
	if got, want := errout.String(), strings.Repeat("x", 1024)+" [output truncated]"; got != want {
		t.Fatalf("truncated output has %d bytes, want %d", len(got), len(want))
	}
}

func TestBufferAcceptsOutputExactlyAtItsLimit(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		b := &Buffer{Max: 4, Truncate: truncate}
		if _, err := io.WriteString(b, "ab"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(b, "cd"); err != nil || b.Exceeded() || b.String() != "abcd" {
			t.Fatalf("truncate=%v: err=%v exceeded=%v kept %q", truncate, err, b.Exceeded(), b.String())
		}
	}
}

// exec.Cmd copies a Stdout or Stderr that is not an *os.File through io.Copy.
func TestBufferHoldsItsLimitThroughExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh")
	}
	out, errout := &Buffer{Max: 64 << 10}, &Buffer{Max: 4096, Truncate: true}
	cmd := exec.Command("/bin/sh", "-c", "head -c 200000 /dev/zero; head -c 200000 /dev/zero >&2")
	cmd.Stdout, cmd.Stderr = out, errout
	_ = cmd.Run()
	if !out.Exceeded() || len(out.Bytes()) > 64<<10 || len(errout.Bytes()) != 4096 {
		t.Fatalf("stdout exceeded=%v kept %d of a 64 KiB limit; stderr kept %d of 4096", out.Exceeded(), len(out.Bytes()), len(errout.Bytes()))
	}
}
