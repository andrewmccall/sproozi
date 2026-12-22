package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A part is left out in steps, each after it failed twice, and only as much of it as
// the step says; the rest is saved. A try that ran out of time with no time for another
// counts twice.
func TestAPartThatKeepsFailingIsLeftOutInSteps(t *testing.T) {
	const other = "0badc0de-0000-4000-8000-000000000001"
	for name, test := range map[string]struct {
		notes string
		saved func(checkpoint.Summary) bool
	}{
		"nothing failed": {"", func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted == nil && s.LeftOut == nil
		}},
		"the workspace failed once": {"failed workspace\n", func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted == nil && s.LeftOut == nil
		}},
		"the workspace was killed twice": {"failed workspace\nruns workspace\n", func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && withoutHistory(s, "memory") && s.LeftOut == nil
		}},
		"the workspace ran out of time in a hurry": {"slow workspace\nslow workspace\n", func(s checkpoint.Summary) bool {
			return withoutHistory(s, "too long") && s.LeftOut == nil
		}},
		"the workspace failed four times": {strings.Repeat("failed workspace\n", 4), func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted.Listed[0].Path == "." && s.LeftOut == nil
		}},
		"the open chat failed twice": {"failed open\nfailed open\n", func(s checkpoint.Summary) bool {
			return s.ThreadID == "" && s.Unopened != nil && s.Omitted == nil && s.LeftOut == nil
		}},
		"the chats failed twice": {"failed chats\nfailed chats\n", func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted == nil && s.LeftOut.Count == 1 && s.LeftOut.Listed[0].Chat == other
		}},
		"the chats failed four times": {strings.Repeat("failed chats\n", 4), func(s checkpoint.Summary) bool {
			return s.ThreadID == "" && s.Unopened != nil && s.Omitted == nil && s.LeftOut.Count == 2
		}},
		"both failed twice": {strings.Repeat("failed workspace\nfailed chats\n", 2), func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && withoutHistory(s, "") && s.LeftOut.Count == 1
		}},
	} {
		t.Run(name, func(t *testing.T) {
			if s := capturedAfter(t, test.notes, other); !test.saved(s) {
				t.Errorf("saved %+v (%+v, %+v, %+v)", s.Open, s.Unopened, s.Omitted, s.LeftOut)
			}
			// What it went by stays for a later stop's try; what ran is no failure.
			data, err := os.ReadFile(filepath.Join(helperDirectory, notesName))
			if err != nil || strings.Contains(string(data), noteRuns) {
				t.Errorf("notes %q, %v", data, err)
			}
		})
	}
}

// withoutHistory reports whether s left out only Git's history, for a reason with word.
func withoutHistory(s checkpoint.Summary, word string) bool {
	return s.Omitted != nil && s.Omitted.Listed[0].Path == ".git" && strings.Contains(s.Omitted.Listed[0].Reason, word)
}

// capturedAfter is what the helper saves, with notes from earlier tries, of a Codex
// session with a second chat, other.
func capturedAfter(t *testing.T, notes, other string) checkpoint.Summary {
	t.Helper()
	s := interrupted.New(t, harness.NativeCodex)
	args := restoredHelper(t, s)
	rows, err := os.ReadFile(s.Journal)
	if err != nil {
		t.Fatal(err)
	}
	rows = bytes.ReplaceAll(rows, []byte(interrupted.Thread), []byte(other))
	if err = os.WriteFile(strings.ReplaceAll(s.Journal, interrupted.Thread, other), rows, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = privatefs.Replace(helperDirectory, notesName, []byte(notes)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = run(args, nil, &out); err != nil {
		t.Fatal(err)
	}
	r, err := checkpoint.NewReader(bytes.NewReader(out.Bytes()), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err = r.Check(); err != nil {
		t.Fatal(err)
	}
	return r.Summary
}

// A try whose time runs out notes its part, twice when there is no time for another.
func TestATryThatRunsOutOfTimeNotesItsPart(t *testing.T) {
	s := interrupted.New(t, harness.NativeCodex)
	args := restoredHelper(t, s)
	for _, hurried := range []bool{false, true} {
		late := append(slices.Clone(args), "--timeout", "1ns")
		if hurried {
			late = append(late, "--hurried")
		}
		if code := exitCode(late, run(late, nil, io.Discard)); code != checkpoint.ExitTryAgain {
			t.Fatalf("a try without time: exit code %d", code)
		}
	}
	n := &notes{}
	if err := n.read(false); err != nil || len(n.failed) != 3 || !n.failed[0].Slow || n.running != "" {
		t.Errorf("noted %+v, %v", n, err)
	}
}

// lateReader holds its first write for hold, counted from when the write comes, so that
// the try's time runs out while it waits however long the try took to get there.
type lateReader struct{ hold time.Duration }

func (r *lateReader) Write(data []byte) (int, error) {
	if r.hold > 0 {
		testutil.PassedDeadline(time.Now().Add(r.hold))
		r.hold = 0
	}
	return len(data), nil
}

// A try whose time runs out while what reads it is slow counts against no part.
func TestASlowReaderCostsNoPart(t *testing.T) {
	s := interrupted.New(t, harness.NativeCodex)
	// Enough that it is written in parts.
	large := make([]byte, 16<<20)
	_, _ = rand.Read(large)
	if err := os.WriteFile(filepath.Join(s.Workspace, "large"), large, 0o600); err != nil {
		t.Fatal(err)
	}
	// The try's time is enough for its parts on a busy machine, and the reader holds
	// the first write for longer than all of it: the time runs out in the reader.
	args := append(restoredHelper(t, s), "--timeout", "10s", "--hurried")
	out := &lateReader{hold: 15 * time.Second}
	if err := run(args, nil, out); exitCode(args, err) != checkpoint.ExitTryAgain {
		t.Fatalf("exit code %d: %v", exitCode(args, err), err)
	}
	n := &notes{}
	if err := n.read(false); err != nil || len(n.failed) != 0 || n.running != "" {
		t.Errorf("noted %+v, %v", n, err)
	}
}

// A capture ends one that still runs and that nobody waits for any more, and never
// runs beside it.
func TestACaptureTakesOver(t *testing.T) {
	privateHelper(t)
	held, _, err := takeOver(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	running := exec.Command("sleep", "600")
	if err = running.Start(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(helperDirectory, lockName)
	if err = os.WriteFile(name, []byte(strconv.Itoa(running.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- errors.Join(running.Wait(), privatefs.UnlockClose(held)) }()
	lock, killed, err := takeOver(t.Context())
	if err != nil || killed {
		t.Fatal(killed, err)
	}
	if err = <-ended; err == nil || err.Error() != "signal: terminated" {
		t.Errorf("the earlier one was not asked to end: %v", err)
	}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err = takeOver(over); !errors.Is(err, context.Canceled) {
		t.Errorf("beside one that runs: %v", err)
	}
	if err = privatefs.UnlockClose(lock); err != nil {
		t.Fatal(err)
	}
}

// One that does not end when it is asked to is killed, and that says nothing about the
// part it was in.
func TestACaptureThatDoesNotEndIsKilled(t *testing.T) {
	privateHelper(t)
	defer func(tries int) { takeOverTries = tries }(takeOverTries)
	takeOverTries = 2
	held, _, err := takeOver(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	running := exec.Command("sh", "-c", "trap '' TERM; echo ready; while :; do sleep 1; done")
	ready, err := running.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = running.Start(); err != nil {
		t.Fatal(err)
	}
	// It ignores SIGTERM from here on.
	if _, err = bufio.NewReader(ready).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	pid := []byte(strconv.Itoa(running.Process.Pid))
	if err = os.WriteFile(filepath.Join(helperDirectory, lockName), pid, 0o600); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- errors.Join(running.Wait(), privatefs.UnlockClose(held)) }()
	(&notes{running: checkpoint.PartWorkspace}).write()
	// Bounded, so that one which is never killed fails here rather than at the test's
	// own time limit: two tries of takeOverEvery each before the kill, and the kill.
	bounded, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	lock, killed, err := takeOver(bounded)
	if err != nil || !killed {
		_ = running.Process.Kill()
		t.Fatal("the earlier one was not killed:", killed, err)
	}
	defer func() { _ = privatefs.UnlockClose(lock) }()
	if err = <-ended; err == nil || err.Error() != "signal: killed" {
		t.Errorf("it was not killed: %v", err)
	}
	n := &notes{}
	if err = n.read(killed); err != nil || len(n.failed) != 0 {
		t.Errorf("noted %+v, %v", n, err)
	}
}

// The check before a stop names what a save would leave out, and touches nothing that a
// later capture goes by.
func TestTheCheckNamesWhatASaveWouldLeaveOut(t *testing.T) {
	privateHelper(t)
	s := interrupted.New(t, harness.NativeCodex)
	check := func() workspace.Omissions {
		t.Helper()
		var out bytes.Buffer
		var o workspace.Omissions
		args := []string{checkpoint.CheckCommand, "--harness", string(s.Kind), "--home", s.Home, "--workspace", s.Workspace}
		if err := run(args, nil, &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	if o := check(); o.Count != 0 {
		t.Errorf("a whole workspace: %+v", o)
	}
	if err := os.WriteFile(filepath.Join(s.Workspace, ".git", "MERGE_HEAD"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := check(); o.Count != 1 || o.Listed[0].Path != ".git" {
		t.Errorf("an unfinished merge: %+v", o)
	}
	if _, err := os.Stat(filepath.Join(helperDirectory, notesName)); !os.IsNotExist(err) {
		t.Errorf("the check left notes: %v", err)
	}
}
