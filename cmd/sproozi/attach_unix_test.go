//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const attachTestID = "11111111-2222-3333-4444-555555555555"

// What a harness's terminal interface may turn on, each with the sequence that
// turns it off again.
var harnessModes = map[string]string{
	"focus reporting":              "\x1b[?1004l",
	"X11 mouse":                    "\x1b[?1000l",
	"button-event mouse":           "\x1b[?1002l",
	"any-event mouse":              "\x1b[?1003l",
	"UTF-8 mouse encoding":         "\x1b[?1005l",
	"SGR mouse encoding":           "\x1b[?1006l",
	"urxvt mouse encoding":         "\x1b[?1015l",
	"bracketed paste":              "\x1b[?2004l",
	"hidden cursor":                "\x1b[?25h",
	"application cursor keys":      "\x1b[?1l",
	"application keypad (66)":      "\x1b[?66l",
	"application keypad (DECKPAM)": "\x1b>",
	"kitty keyboard stack":         "\x1b[<99u",
	"modifyOtherKeys":              "\x1b[>4m",
	"synchronized output":          "\x1b[?2026l",
	"SGR attributes":               "\x1b[0m",
}

// openTerminal opens a pseudo-terminal and returns its terminal side and
// mode, closing both sides when the test ends.
func openTerminal(t *testing.T) (ptmx, tty *os.File, cooked *term.State) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = ptmx.Close(); _ = tty.Close() })
	cooked, err = term.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return ptmx, tty, cooked
}

// attachOn runs attach with tty as standard input and returns what it wrote
// to standard output. A panic in connect is recovered after attach's own
// deferred work.
func attachOn(t *testing.T, ctx context.Context, tty *os.File, allowClipboard bool,
	connect attachment) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(testutil.PrivateDir(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = tty, out
	func() {
		defer func() { _ = recover() }()
		err = attachTerminal(ctx, attachTestID, "", allowClipboard, connect)
	}()
	os.Stdin, os.Stdout = stdin, stdout
	data, readErr := os.ReadFile(out.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(data), err
}

// writes is an attachment the session accepts, that writes parts to the
// terminal and then ends with end.
func writes(end func() error, parts ...string) attachment {
	return func(_ context.Context, _ io.Reader, output io.Writer, _ <-chan home.TerminalSize, attached func()) error {
		attached()
		for _, part := range parts {
			_, _ = io.WriteString(output, part)
		}
		return end()
	}
}

// TestAttachRestoresTerminalOnEveryExit drives attach on a real terminal with
// an attachment that writes what a harness's interface writes and then ends
// each way an attachment can end. Each way leaves the terminal out of raw mode
// with every mode a harness may have set turned off.
func TestAttachRestoresTerminalOnEveryExit(t *testing.T) {
	_, tty, cooked := openTerminal(t)
	agent := "\x1b[?1049h\x1b[?1004h\x1b[?1006h\x1b[?1000h\x1b[?2004h\x1b[?25l\x1b[?1h\x1b=\x1b[>1u\x1b[?2026h\x1b[1;31m"
	for _, tc := range []struct {
		name string
		end  func(cancel context.CancelFunc) error
	}{
		{"detached", func(context.CancelFunc) error { return nil }},
		{"agent ended", func(context.CancelFunc) error { return home.ErrTerminalClosed }},
		{"connection lost", func(context.CancelFunc) error { return errors.New("home: control socket closed") }},
		{"signal", func(cancel context.CancelFunc) error { cancel(); return context.Canceled }},
		{"panic", func(context.CancelFunc) error { panic("attachment failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			data, err := attachOn(t, ctx, tty, false, writes(func() error { return tc.end(cancel) }, agent))
			after, found := strings.CutPrefix(data, agent)
			if !found {
				t.Fatalf("terminal received %q, not the agent's output first", data)
			}
			modes := map[string]string{"alternate screen": "\x1b[?1049l"}
			maps.Copy(modes, harnessModes)
			for mode, off := range modes {
				if !strings.Contains(after, off) {
					t.Errorf("%s left on after attach ended (%v): terminal received %q after the agent's output",
						mode, err, after)
				}
			}
			if now, _ := term.GetState(int(tty.Fd())); !reflect.DeepEqual(now, cooked) {
				t.Errorf("terminal left in raw mode after attach ended (%v)", err)
			}
		})
	}
}

// An agent that ends is no failure of attach.
func TestAttachSucceedsWhenTheAgentEnds(t *testing.T) {
	_, tty, _ := openTerminal(t)
	ended := writes(func() error { return home.ErrTerminalClosed }, "bye")
	if _, err := attachOn(t, t.Context(), tty, false, ended); err != nil {
		t.Fatal(err)
	}
}

// TestAttachLeavesAlternateScreenOnlyWhenOn: the reset leaves the alternate
// screen, with the mode that switched to it, only when the session's output
// left the terminal there, however its sequences were split or combined.
func TestAttachLeavesAlternateScreenOnlyWhenOn(t *testing.T) {
	_, tty, _ := openTerminal(t)
	for name, tc := range map[string]struct {
		parts []string
		want  string
	}{
		"never switched":     {[]string{"text \x1b[?1004h\x1b[31m"}, ""},
		"switched back":      {[]string{"\x1b[?1049h", "screen", "\x1b[?1049l"}, ""},
		"1049":               {[]string{"\x1b[?1049h"}, "\x1b[?1049l"},
		"47":                 {[]string{"\x1b[?47h"}, "\x1b[?47l"},
		"1047 combined":      {[]string{"\x1b[?1004;1047;2004h"}, "\x1b[?1047l"},
		"split across reads": {[]string{"\x1b[?1004;10", "49h"}, "\x1b[?1049l"},
		"split at ESC":       {[]string{"\x1b", "[?1049h"}, "\x1b[?1049l"},
		"not private":        {[]string{"\x1b[1049h"}, ""},
		"full reset":         {[]string{"\x1b[?1049h", "\x1bc"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := attachOn(t, t.Context(), tty, false, writes(func() error { return nil }, tc.parts...))
			if err != nil {
				t.Fatal(err)
			}
			after, found := strings.CutPrefix(data, strings.Join(tc.parts, ""))
			if !found {
				t.Fatalf("terminal received %q, not the agent's output first", data)
			}
			if got := after[:len(after)-len(terminalReset)]; got != tc.want || !strings.HasSuffix(after, terminalReset) {
				t.Errorf("terminal received %q after the agent's output, want %q then the reset", after, tc.want)
			}
		})
	}
}

// TestRefusedAttachWritesNothing: a session that refuses the attachment never
// drew on the terminal, so attach leaves raw mode and writes no reset before
// its error.
func TestRefusedAttachWritesNothing(t *testing.T) {
	_, tty, cooked := openTerminal(t)
	refused := errors.New("session is retained")
	data, err := attachOn(t, t.Context(), tty, false,
		func(context.Context, io.Reader, io.Writer, <-chan home.TerminalSize, func()) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("attach returned %v, want the refusal", err)
	}
	if data != "" {
		t.Errorf("a refused attach wrote %q to the terminal", data)
	}
	if now, _ := term.GetState(int(tty.Fd())); !reflect.DeepEqual(now, cooked) {
		t.Error("terminal left in raw mode after a refused attach")
	}
}

// TestAttachDiscardsPendingInput: a terminal's reply that arrives while the
// session is attached but is not read before attach ends never reaches the
// next program to read the terminal, the user's shell.
func TestAttachDiscardsPendingInput(t *testing.T) {
	ptmx, tty, cooked := openTerminal(t)
	_, err := attachOn(t, t.Context(), tty, false, writes(func() error {
		// The terminal answers a query (focus and a device attributes reply)
		// that nothing reads before the session detaches: the session
		// detaches once the reply waits in the terminal's input queue.
		reply := "\x1b[I\x1b[?62;22c"
		if _, err := ptmx.WriteString(reply); err != nil {
			return err
		}
		// The raw terminal is readable once the reply, written at once, is
		// in its input queue; nothing reads it.
		ready := []unix.PollFd{{Fd: int32(tty.Fd()), Events: unix.POLLIN}}
		for {
			n, err := unix.Poll(ready, 30_000)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || n != 1 {
				return fmt.Errorf("the terminal's reply never reached its input queue: %d, %v", n, err)
			}
			return nil
		}
	}, "\x1b[?1004h\x1b[c"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = term.MakeRaw(int(tty.Fd())); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = term.Restore(int(tty.Fd()), cooked) }()
	if _, err = ptmx.WriteString("next"); err != nil {
		t.Fatal(err)
	}
	var read []byte
	buf := make([]byte, 64)
	for !strings.HasSuffix(string(read), "next") {
		n, err := tty.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		read = append(read, buf[:n]...)
	}
	if string(read) != "next" {
		t.Errorf("the shell after attach read %q, want only what was typed after it", read)
	}
}

// TestAttachDropsClipboardSequences: the session's clipboard writes and reads
// never reach the user's terminal; --allow-clipboard passes the writes, never
// the reads. The output around them passes unchanged.
func TestAttachDropsClipboardSequences(t *testing.T) {
	_, tty, _ := openTerminal(t)
	osc52Write := "\x1b]52;c;ZWNobyBwd25lZA==\x07"
	kittyWrite := "\x1b]5522;type=write\x1b\\\x1b]5522;type=wdata;ZWNobw==\x1b\\\x1b]5522;type=wdata\x1b\\"
	itermCopy := "\x1b]1337;CopyToClipboard=\x07"
	itermEnd := "\x1b]1337;EndCopy\x07"
	reads := "\x1b]52;c;?\x07\x1b]5522;type=read;Lg==\x1b\\"
	parts := []string{"before ", osc52Write[:5], osc52Write[5:], kittyWrite, itermCopy, "copied", itermEnd, reads,
		"\x1b]1337;SetUserVar=a=Yg==\x07", "after"}
	for _, tc := range []struct {
		allow bool
		want  string
	}{
		{false, "before copied\x1b]1337;SetUserVar=a=Yg==\x07after"},
		{true, "before " + osc52Write + kittyWrite + itermCopy + "copied" + itermEnd +
			"\x1b]1337;SetUserVar=a=Yg==\x07after"},
	} {
		data, err := attachOn(t, t.Context(), tty, tc.allow, writes(func() error { return nil }, parts...))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSuffix(data, terminalReset); got != tc.want {
			t.Errorf("allow clipboard %v: terminal received %q, want %q", tc.allow, got, tc.want)
		}
	}
}
