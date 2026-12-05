//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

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
	"alternate screen (1049)":      "\x1b[?1049l",
	"alternate screen (1047)":      "\x1b[?1047l",
	"alternate screen (47)":        "\x1b[?47l",
	"hidden cursor":                "\x1b[?25h",
	"application cursor keys":      "\x1b[?1l",
	"application keypad (66)":      "\x1b[?66l",
	"application keypad (DECKPAM)": "\x1b>",
	"kitty keyboard stack":         "\x1b[<99u",
	"synchronized output":          "\x1b[?2026l",
	"SGR attributes":               "\x1b[0m",
}

// TestAttachRestoresTerminalOnEveryExit drives attach on a real terminal with
// an attachment that writes what a harness's interface writes and then ends
// each way an attachment can end. Each way leaves the terminal out of raw mode
// with every mode a harness may have set turned off.
func TestAttachRestoresTerminalOnEveryExit(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = ptmx.Close(); _ = tty.Close() }()
	cooked, err := term.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	agent := "\x1b[?1049h\x1b[?1004h\x1b[?1006h\x1b[?1000h\x1b[?2004h\x1b[?25l\x1b[?1h\x1b=\x1b[>1u\x1b[?2026h\x1b[1;31m"
	for _, tc := range []struct {
		name string
		end  func(cancel context.CancelFunc) error
	}{
		{"detached", func(context.CancelFunc) error { return nil }},
		{"connection lost", func(context.CancelFunc) error { return errors.New("home: control socket closed") }},
		{"signal", func(cancel context.CancelFunc) error { cancel(); return context.Canceled }},
		{"panic", func(context.CancelFunc) error { panic("attachment failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := os.CreateTemp(testutil.PrivateDir(t), "out")
			if err != nil {
				t.Fatal(err)
			}
			stdin, stdout := os.Stdin, os.Stdout
			os.Stdin, os.Stdout = tty, out
			defer func() { os.Stdin, os.Stdout = stdin, stdout }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			func() {
				defer func() { _ = recover() }()
				err = attachTerminal(ctx, "11111111-2222-3333-4444-555555555555", "",
					func(_ context.Context, _ io.Reader, output io.Writer, _ <-chan home.TerminalSize, attached func()) error {
						attached()
						_, _ = io.WriteString(output, agent)
						return tc.end(cancel)
					})
			}()
			os.Stdin, os.Stdout = stdin, stdout
			data, readErr := os.ReadFile(out.Name())
			if readErr != nil {
				t.Fatal(readErr)
			}
			after, found := strings.CutPrefix(string(data), agent)
			if !found {
				t.Fatalf("terminal received %q, not the agent's output first", data)
			}
			for mode, off := range harnessModes {
				if !strings.Contains(after, off) {
					t.Errorf("%s left on after attach ended (%v): terminal received %q after the agent's output",
						mode, err, after)
				}
			}
			now, stateErr := term.GetState(int(tty.Fd()))
			if stateErr != nil {
				t.Fatal(stateErr)
			}
			if !reflect.DeepEqual(now, cooked) {
				t.Errorf("terminal left in raw mode after attach ended (%v)", err)
			}
		})
	}
}

// TestRefusedAttachWritesNothing: a session that refuses the attachment never
// drew on the terminal, so attach leaves raw mode and writes no reset before
// its error.
func TestRefusedAttachWritesNothing(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = ptmx.Close(); _ = tty.Close() }()
	cooked, err := term.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(testutil.PrivateDir(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = tty, out
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	refused := errors.New("session is retained")
	err = attachTerminal(t.Context(), "11111111-2222-3333-4444-555555555555", "",
		func(context.Context, io.Reader, io.Writer, <-chan home.TerminalSize, func()) error { return refused })
	os.Stdin, os.Stdout = stdin, stdout
	if !errors.Is(err, refused) {
		t.Fatalf("attach returned %v, want the refusal", err)
	}
	if data, _ := os.ReadFile(out.Name()); len(data) != 0 {
		t.Errorf("a refused attach wrote %q to the terminal", data)
	}
	if now, _ := term.GetState(int(tty.Fd())); !reflect.DeepEqual(now, cooked) {
		t.Error("terminal left in raw mode after a refused attach")
	}
}
