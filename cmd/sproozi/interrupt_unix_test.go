//go:build !windows

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Ctrl-C at one of init's questions, or at the hidden key prompt of init or
// credentials set, ends the command at once, and the prompt leaves the
// terminal echoing as before.
func TestCtrlCAtASetupPromptEndsTheCommand(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		args         []string
	}{
		{"init question", "Choose 1-", []string{"init"}},
		{"hidden key", "(input hidden)", []string{"credentials", "set", "codex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(testutil.PrivateDir(t), "root")
			writeTestConfig(t, root, false)
			if err := testutil.WriteFile(filepath.Join(root, "installation.json"),
				[]byte(`{"version":1,"id":"0a1b2c3d"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			ptmx, tty, err := pty.Open()
			if err != nil {
				t.Skip(err)
			}
			// The interrupted command leaves its read of the terminal behind,
			// as the exiting CLI does. On macOS, closing a terminal while a
			// hidden read waits on it blocks, so tty is left for the test
			// process to close when it exits.
			defer func() { _ = ptmx.Close() }()
			before, err := term.GetState(int(tty.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var shown bytes.Buffer
			go func() {
				buf := make([]byte, 1024)
				for {
					n, err := ptmx.Read(buf)
					mu.Lock()
					shown.Write(buf[:n])
					mu.Unlock()
					if err != nil {
						return
					}
				}
			}()
			stdin, stderr := os.Stdin, os.Stderr
			os.Stdin, os.Stderr = tty, tty
			defer func() { os.Stdin, os.Stderr = stdin, stderr }()
			done := make(chan string, 1)
			go func() {
				_, _, errOut := runCLI(append(tc.args, "--root", root)...)
				done <- errOut
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				mu.Lock()
				asked := strings.Contains(shown.String(), tc.prompt)
				mu.Unlock()
				if asked {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("no prompt %q; terminal showed %q", tc.prompt, shown.String())
				}
				select {
				case errOut := <-done:
					t.Fatalf("the command ended before its prompt: %s", errOut)
				case <-time.After(10 * time.Millisecond):
				}
			}
			// The terminal turns Ctrl-C into SIGINT for the process.
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			select {
			case errOut := <-done:
				if !strings.Contains(errOut, "interrupted") {
					t.Errorf("Ctrl-C ended the command with %q", errOut)
				}
			case <-time.After(5 * time.Second):
				// End the line, so a read the command still waits on returns
				// before the terminal closes; a pending read can hang close.
				_, _ = ptmx.Write([]byte("\n"))
				t.Fatal("Ctrl-C at the prompt did not end the command")
			}
			if after, err := term.GetState(int(tty.Fd())); err != nil || !reflect.DeepEqual(before, after) {
				t.Errorf("the prompt left the terminal changed: %v", err)
			}
		})
	}
}
