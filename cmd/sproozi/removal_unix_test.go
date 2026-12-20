//go:build !windows

package main

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
)

// runAtTerminal runs one command with a terminal on standard input and
// standard error, types answer, and returns its exit status, standard output
// and what the terminal showed, errors included.
func runAtTerminal(t *testing.T, answer string, args ...string) (int, string, string) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = ptmx.Close() }()
	if _, err = ptmx.WriteString(answer); err != nil {
		t.Fatal(err)
	}
	stdin, stderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = tty, tty
	code, out, errOut := runCLI(args...)
	os.Stdin, os.Stderr = stdin, stderr
	// The last line marks the end of what the command showed.
	const end = "end of terminal"
	if _, err = tty.WriteString(end); err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	_ = ptmx.SetReadDeadline(time.Now().Add(10 * time.Second))
	for buf := make([]byte, 4096); !strings.Contains(shown.String(), end); {
		n, err := ptmx.Read(buf)
		shown.Write(buf[:n])
		if err != nil {
			t.Fatalf("reading the terminal: %v after %q", err, shown.String())
		}
	}
	_ = tty.Close()
	return code, out, strings.ReplaceAll(shown.String(), "\r\n", "\n") + errOut
}

const copyOutAnchor = "docs/guides/local-sessions.md#copy-a-sessions-work-into-your-repository"

// rm of a session that kept work says it may be the only copy and how to
// copy it out, and deletes only after a yes. Scripts are never asked.
func TestRemoveAsksBeforeDeletingKeptWork(t *testing.T) {
	kept := home.Status{ID: remoteTestID, Ownership: "home", Phase: "retained", CheckpointInfo: &checkpoint.Metadata{}}
	failed, cancelled, empty := kept, kept, kept
	failed.Phase, cancelled.Phase, empty.CheckpointInfo = "failed", "cancelled", nil
	for _, tc := range []struct {
		name            string
		status          home.Status
		answer          string
		flags           []string
		asked, deletion bool
	}{
		{"no", kept, "n\n", nil, true, false},
		{"Enter", kept, "\n", nil, true, false},
		{"end of input", kept, "\x04", nil, true, false},
		{"yes", kept, "y\n", nil, true, true},
		{"failed", failed, "n\n", nil, true, false},
		{"cancelled, so nothing to copy", cancelled, "", nil, false, true},
		{"stopped before any work was kept", empty, "", nil, false, true},
		{"--yes", kept, "", []string{"--yes"}, false, true},
		{"--json", kept, "", []string{"--json"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket, requests := fakeService(t, func(home.Request) home.Response { return home.Response{Status: &tc.status} })
			code, out, shown := runAtTerminal(t, tc.answer,
				append([]string{"rm", remoteTestID, testSocketFlag, socket}, tc.flags...)...)
			asked := strings.Contains(shown, "may exist nowhere else") && strings.Contains(shown, copyOutAnchor) &&
				strings.Contains(shown, "Delete session 4215d7d1? [y/N]")
			deleted := slices.ContainsFunc(*requests, func(r home.Request) bool { return r.Action == home.ActionRemove })
			if asked != tc.asked || deleted != tc.deletion || (code == 0) != tc.deletion {
				t.Fatalf("asked %v, deleted %v, exited %d: %q %q", asked, deleted, code, out, shown)
			}
			if !deleted && !strings.Contains(shown, "session "+remoteTestID+" was not deleted") {
				t.Fatalf("did not say the session was kept: %q", shown)
			}
		})
	}
}

// What the person was told of a damaged session goes with the request, so the service can
// refuse one that has changed while the question waited.
func TestRemoveSendsTheVerdictThatWasConfirmed(t *testing.T) {
	damaged := home.Status{ID: remoteTestID, Phase: string(home.PhaseDamaged), Problem: "x.json is empty"}
	socket, requests := fakeService(t, func(home.Request) home.Response { return home.Response{Status: &damaged} })
	code, _, shown := runAtTerminal(t, "y\n", "rm", remoteTestID, testSocketFlag, socket)
	last := (*requests)[len(*requests)-1]
	if code != 0 || last.Action != home.ActionRemove || last.Confirmed == "" || last.Confirmed != damaged.Verdict() {
		t.Fatalf("exited %d after %+v: %q", code, last, shown)
	}
}

// Without a terminal rm deletes as before, with the same output.
func TestRemoveWithoutATerminalDoesNotAsk(t *testing.T) {
	socket, requests := fakeService(t, func(home.Request) home.Response {
		return home.Response{Status: &home.Status{ID: remoteTestID, Phase: "retained",
			CheckpointInfo: &checkpoint.Metadata{}}}
	})
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	stdin := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = stdin }()
	code, out, stderr := runCLI("rm", remoteTestID, testSocketFlag, socket)
	if code != 0 || out != "Deleted session "+remoteTestID+".\n" || stderr != "" || len(*requests) != 1 {
		t.Fatalf("exited %d: %q %q after %+v", code, out, stderr, *requests)
	}
}

// rm --cluster asks the same, and names the pull that brings the work here.
// The cluster's record of a pulled session holds no only copy.
func TestRemoteRemoveAsksBeforeDeletingKeptWork(t *testing.T) {
	view := interactiveView(work.PhaseRetained)
	view.CheckpointDigest = strings.Repeat("a", 64)
	f := serveFakeExecutor(t, view)
	code, _, shown := runAtTerminal(t, "n\n", "rm", remoteTestID, "--cluster")
	if code != 1 || len(f.recorded("remove")) != 0 || !strings.Contains(shown, `"sproozi pull 4215d7d1"`) ||
		!strings.Contains(shown, copyOutAnchor) {
		t.Fatalf("no: exited %d: %q", code, shown)
	}
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	if code, _, shown = runAtTerminal(t, "y\n", "rm", remoteTestID, "--cluster"); code != 0 ||
		len(f.recorded("remove")) != 1 {
		t.Fatalf("yes: exited %d: %q", code, shown)
	}
	view.Phase = work.PhasePulled
	f.reply("info", f.answerView(view))
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	if code, _, shown = runAtTerminal(t, "", "rm", remoteTestID, "--cluster"); code != 0 ||
		strings.Contains(shown, "Delete session") {
		t.Fatalf("pulled: exited %d: %q", code, shown)
	}
	// A state the cluster did not give is never taken for nothing to lose.
	for body, asked := range map[string]bool{`{"error":"denied"}`: true, `{"error":"unavailable"}`: false} {
		status := http.StatusServiceUnavailable
		if asked {
			status = http.StatusForbidden
		}
		f.reply("info", answerStatus(status, body))
		if code, _, shown = runAtTerminal(t, "n\n", "rm", remoteTestID, "--cluster"); code != 1 ||
			strings.Contains(shown, "Delete session") != asked || len(f.recorded("remove")) != 2 {
			t.Errorf("%s: exited %d: %q", body, code, shown)
		}
	}
}
