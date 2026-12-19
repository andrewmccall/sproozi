package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
)

// hostile is text a sandbox controls: clipboard writes by both introducers, a
// title and a carriage return, around text that must stay readable.
const (
	hostile      = "Done: £5\n\tnext\x1b]52;c;QUJD\x07\u009d52;c;QUJD\u009c\x1b]0;title\x07\rover\x7f"
	hostilePlain = "Done: £5\n\tnext?]52;c;QUJD??52;c;QUJD??]0;title??over?"
)

// No text a sandbox controls reaches the terminal with a control character,
// whichever command prints it, and it stays readable. JSON keeps the text.
func TestSandboxTextIsPrintedWithoutControls(t *testing.T) {
	check := func(t *testing.T, got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("printed %q, want it to hold %q", got, want)
		}
		if strings.ContainsAny(got, "\x1b\x07\r\x7f\u009c\u009d") {
			t.Errorf("printed a control character: %q", got)
		}
	}
	indented := strings.ReplaceAll(hostilePlain, "\n", "\n           ")

	t.Run("remote task result", func(t *testing.T) {
		view := interactiveView(work.PhaseRetained)
		view.Mode, view.Result = "", hostile
		serveFakeExecutor(t, view)
		_, out, _ := runCLI(cmdStatus, remoteTestID, "--remote")
		check(t, out, "\n\n"+hostilePlain+"\n")
		_, out, _ = runCLI(cmdStatus, remoteTestID, "--remote", "--json")
		var read work.View
		if err := json.Unmarshal([]byte(out), &read); err != nil || read.Result != hostile {
			t.Errorf("JSON result %q, %v", read.Result, err)
		}
	})
	t.Run("remote exit output", func(t *testing.T) {
		view := interactiveView(work.PhaseFailed)
		view.Exit = &session.Exit{Code: 2, Output: hostile}
		f := serveFakeExecutor(t, view)
		f.reply("stop", f.answerView(view))
		for _, action := range []string{cmdStatus, cmdStop} {
			_, out, _ := runCLI(action, remoteTestID, "--remote")
			check(t, out, indented)
		}
	})

	local := func(t *testing.T, response home.Response) []string {
		t.Helper()
		root := shortTempDir(t)
		writeTestConfig(t, root, false)
		socket, _ := fakeService(t, func(home.Request) home.Response { return response })
		return []string{remoteTestID, "--config", root + "/config.json", testSocketFlag, socket}
	}
	t.Run("local exit output", func(t *testing.T) {
		args := local(t, home.Response{Status: &home.Status{ID: remoteTestID, Harness: "codex", Phase: "retained",
			Exit: &session.Exit{Code: 3, Output: hostile}}})
		for _, action := range []string{cmdStatus, cmdStop} {
			_, out, _ := runCLI(append([]string{action}, args...)...)
			check(t, out, indented)
		}
	})
	// A failed stop's error carries what the sandbox said it waits for, or
	// the standard error of the control client run in the sandbox.
	t.Run("local error", func(t *testing.T) {
		args := local(t, home.Response{Error: "docker fixed operation failed: exit status 1: " + hostile, Rejected: true})
		_, _, errOut := runCLI(append([]string{cmdStop}, args...)...)
		check(t, errOut, "exit status 1: "+hostilePlain)
	})
}

// What the CLI prints on standard error itself, such as a catalogue that did
// not answer or the service's log in the foreground, goes the same way.
func TestStandardErrorIsPlain(t *testing.T) {
	got := captureStderr(t, func() { _, _ = plainStderr().Write([]byte("a\r\n" + hostile + "\xff\n")) })
	if want := "a\n" + hostilePlain + "\ufffd\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
}
