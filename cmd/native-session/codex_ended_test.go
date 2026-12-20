package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// quittingHarness stands in for Codex: it exits 0 once it reads /quit,
// and reads Ctrl+C as a key.
const quittingHarness = `stty -echo -isig; echo ready; while IFS= read -r line; do ` +
	`case "$line" in */quit*) exit 0;; esac; done`

const (
	secondTurnStarted = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}` + "\n"
	secondTurnErrored = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-two",` +
		`"last_agent_message":null,"error":{"message":"exceeded retry limit, last status: 429 Too Many Requests"}}}` + "\n"
	secondTurnAborted = `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-two",` +
		`"reason":"interrupted"}}` + "\n"
	secondTurnComplete = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-two"}}` + "\n"
	thirdTurnStarted   = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-three"}}` + "\n"
	thirdTurnComplete  = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-three"}}` + "\n"
	shellCommandOnly   = `{"type":"session_meta","payload":{"id":"` + selected + `","cli_version":"0.178.0",` +
		`"cwd":"/workspace/session/workspace"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text",` +
		`"text":"<user_shell_command>\n<command>\nls\n</command>\n</user_shell_command>"}]}}` + "\n" +
		secondTurnComplete
)

// codexVisit is an active first visit of Codex with rows as its journal,
// last written written ago. The returned function appends to the journal.
func codexVisit(t *testing.T, rows string, written time.Duration) (*server, func(string)) {
	t.Helper()
	home, _, _ := recordedHomes(t)
	dir := filepath.Join(home, "sessions", "2026", "10", "11")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "rollout-2026-10-11T12-00-00-"+selected+".jsonl")
	if err := os.WriteFile(name, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-written)
	if err := os.Chtimes(name, at, at); err != nil {
		t.Fatal(err)
	}
	native := startNative(t, quittingHarness, time.Time{})
	if !testutil.Eventually(30*time.Second, func() bool { return strings.Contains(string(native.Tail(64)), "ready") }) {
		t.Fatal("the stand-in harness did not start")
	}
	s := &server{native: native, life: lifecycle{phase: phaseActive}, done: make(chan struct{}),
		config: config{Harness: harness.NativeCodex, InstructionDigest: digest(), RolloutMaxBytes: 1 << 20}}
	return s, func(more string) {
		f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, err = f.WriteString(more)
			_ = f.Close()
		}
		if err != nil {
			t.Error(err)
		}
	}
}

func boundQuiesce(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := quiesceWait
	quiesceWait = wait
	t.Cleanup(func() { quiesceWait = previous })
}

// Codex whose last turn ended without completing is idle: a stop ends it and
// keeps the conversation, rather than waiting for a turn that is over.
func TestCodexStopsAfterATurnThatEndedWithoutCompleting(t *testing.T) {
	for name, rows := range map[string]string{
		"provider error": journal("") + secondTurnStarted + secondTurnErrored,
		"interrupted":    journal("") + secondTurnStarted + secondTurnAborted,
		"shell command":  shellCommandOnly,
	} {
		t.Run(name, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			s, _ := codexVisit(t, rows, time.Minute)
			started := time.Now()
			r := s.quiesce()
			if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != selected || r.TurnID != "turn-two" ||
				r.Turnless || r.Exit == nil || r.Exit.Reason != string(nativepty.NativeExit) {
				t.Fatalf("stop after an ended turn: %+v, exit %+v", r, r.Exit)
			}
			if elapsed := time.Since(started); elapsed > 3*time.Second {
				t.Fatalf("the stop of an idle Codex took %s", elapsed)
			}
		})
	}
}

// A running turn is waited for, however the turn before it ended.
func TestCodexStopWaitsForARunningTurn(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for name, rows := range map[string]string{
		"after a completed turn": journal("") + secondTurnStarted,
		"after an errored turn":  journal("") + secondTurnStarted + secondTurnErrored + thirdTurnStarted,
		"after an aborted turn":  journal("") + secondTurnStarted + secondTurnAborted + thirdTurnStarted,
		"half-written end":       journal("") + secondTurnStarted + strings.TrimSuffix(secondTurnErrored, "\n"),
		"unknown row": journal("") + secondTurnStarted +
			`{"type":"event_msg","payload":{"type":"turn_paused"}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := codexVisit(t, rows, time.Minute)
			want := "the current Codex turn to complete"
			if name == "half-written end" {
				want = "Codex, whose conversation files have an incomplete line"
			}
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != want {
				t.Fatalf("stop during a running turn: %+v", r)
			}
			select {
			case <-s.native.Done():
				t.Fatal("the stop ended Codex during its turn")
			default:
			}
		})
	}
}

// Codex submits a prompt queued during a turn just after that turn ends: the
// pinned client took up to 185 ms. The stop waits for the queued turn too.
func TestCodexStopWaitsForAPromptQueuedBehindTheEndedTurn(t *testing.T) {
	for name, end := range map[string]string{"errored": secondTurnErrored, "aborted": secondTurnAborted,
		"completed": secondTurnComplete} {
		t.Run(name, func(t *testing.T) {
			boundQuiesce(t, time.Minute)
			// The turn ended as the stop arrives, so its queued prompt has yet
			// to start.
			s, write := codexVisit(t, journal("")+secondTurnStarted+end, 0)
			stopped := make(chan response, 1)
			go func() { stopped <- s.quiesce() }()
			waitFor := func(what string) {
				if !testutil.Eventually(30*time.Second, func() bool {
					s.mu.Lock()
					gated := s.life.phase == phaseGated
					s.mu.Unlock()
					return gated && s.waitingFor() == what
				}) {
					t.Errorf("the stop does not wait for %s", what)
				}
			}
			waitFor("Codex's session journal to settle")
			write(thirdTurnStarted)
			waitFor("the current Codex turn to complete")
			write(thirdTurnComplete)
			if r := <-stopped; r.State != harness.NativeStopped || r.TurnID != "turn-three" {
				t.Fatalf("stop with a queued prompt: %+v", r)
			}
		})
	}
}

// A prompt typed just before the stop may not have reached the journal yet,
// so an earlier ended turn counts only once the input settled.
func TestCodexStopWaitsForInputTypedJustBeforeIt(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	s, _ := codexVisit(t, journal("")+secondTurnStarted+secondTurnAborted, time.Minute)
	s.inputGeneration, s.lastInputAt = 1, time.Now()
	if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != "Codex's session journal to settle" {
		t.Fatalf("stop with unsettled input: %+v", r)
	}
}

// A task's stop is its completion, so a turn that ended on an error is not
// one: the failed task is never reported as finished.
func TestCodexTaskNeedsACompletedTurn(t *testing.T) {
	const task = "Fix the fixture"
	prompt := `{"type":"response_item","payload":{"type":"message","role":"user","content":[` +
		`{"type":"input_text","text":"` + task + `"}]}}` + "\n"
	for name, tc := range map[string]struct {
		end  string
		done bool
	}{"errored": {secondTurnErrored, false}, "aborted": {secondTurnAborted, false},
		"completed": {secondTurnComplete, true}} {
		t.Run(name, func(t *testing.T) {
			home := writeJournal(t, journal("")+secondTurnStarted+prompt+tc.end)
			if _, _, err := observeTaskTurn(home, selected, 1<<20, task); (err == nil) != tc.done {
				t.Fatalf("task completion %v, want done %v", err, tc.done)
			}
		})
	}
}
