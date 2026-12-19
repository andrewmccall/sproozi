package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	waitsForCopilotTurn    = "the current Copilot turn to complete"
	waitsForCopilotJournal = "Copilot's session journal to settle"
	// copilotEndedFixtures are journals the pinned client wrote.
	copilotEndedFixtures = "../../internal/harness/testdata/copilot/1.0.127-ended/"
)

func copilotEndedJournal(t *testing.T, fixture string) string {
	t.Helper()
	data, err := os.ReadFile(copilotEndedFixtures + fixture + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// copilotVisit is an active visit of Copilot with rows as its journal, last
// written written ago. The returned function appends to the journal.
func copilotVisit(t *testing.T, rows string, written time.Duration) (*server, func(string)) {
	t.Helper()
	_, _, home := recordedHomes(t)
	var start struct {
		Data struct {
			SessionID string `json:"sessionId"`
		} `json:"data"`
	}
	line, _, _ := strings.Cut(rows, "\n")
	if err := json.Unmarshal([]byte(line), &start); err != nil {
		t.Fatal(err)
	}
	path, err := harness.CopilotEventsPath(start.Data.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(home, path)
	if err = os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-written)
	if err = os.Chtimes(name, at, at); err != nil {
		t.Fatal(err)
	}
	s := &server{native: startIdleNative(t), life: lifecycle{phase: phaseActive}, done: make(chan struct{}),
		launchID: start.Data.SessionID, config: config{Harness: harness.NativeCopilot, RolloutMaxBytes: 1 << 20}}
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

// Copilot whose last turn ended without completing is idle: a stop ends it
// and keeps the conversation, rather than waiting for a turn that is over.
func TestCopilotStopsAfterATurnThatEndedWithoutCompleting(t *testing.T) {
	for _, fixture := range []string{"provider-error", "provider-error-after-tool", "interrupted-reply",
		"interrupted-tool", "interrupted-before-output"} {
		t.Run(fixture, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			s, _ := copilotVisit(t, copilotEndedJournal(t, fixture), time.Minute)
			r := s.quiesce()
			if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != s.launchID || r.TurnID == "" ||
				r.Turnless || r.Exit == nil || r.Exit.Reason != string(nativepty.ForcedStop) {
				t.Fatalf("stop after an ended turn: %+v, exit %+v", r, r.Exit)
			}
		})
	}
}

// A running turn is waited for. Copilot writes nothing while it retries a
// refused call, so a journal quiet for a minute still has one.
func TestCopilotStopWaitsForARunningTurn(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for name, rows := range map[string]string{
		"retrying":         copilotEndedJournal(t, "retrying"),
		"running tool":     copilotEndedJournal(t, "running-tool"),
		"half-written end": strings.TrimSuffix(copilotEndedJournal(t, "provider-error"), "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := copilotVisit(t, rows, time.Minute)
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForCopilotTurn {
				t.Fatalf("stop during a running turn: %+v", r)
			}
			select {
			case <-s.native.Done():
				t.Fatal("the stop ended Copilot during its turn")
			default:
			}
		})
	}
}

// Copilot's question to the person would hold a stop, which pauses the input
// that answers it, so the supervisor reports it first. Another tool's call
// holds a stop only until it ends.
func TestCopilotReportsAQuestionThatWouldHoldAStop(t *testing.T) {
	call := func(tool string) string {
		return copilotEndedJournal(t, "interrupted-then-completed") +
			`{"type":"tool.execution_start","data":{"toolCallId":"asked","toolName":"` + tool + `"}}` + "\n"
	}
	answered := call("ask_user") + `{"type":"tool.execution_complete","data":{"toolCallId":"asked"}}` + "\n"
	for name, tc := range map[string]struct {
		rows string
		want bool
	}{"question": {call("ask_user"), true}, "answered": {answered, false}, "command": {call("bash"), false}} {
		t.Run(name, func(t *testing.T) {
			s, _ := copilotVisit(t, tc.rows, time.Minute)
			r := s.status()
			if r.State != harness.NativeActive || (r.Waiting != "") != tc.want ||
				strings.Contains(r.Waiting, "question") != tc.want {
				t.Fatalf("status: %+v", r)
			}
		})
	}
}

// Copilot submits a prompt queued during a turn just after that turn ends.
// The stop waits for the queued turn too.
func TestCopilotStopWaitsForAPromptQueuedBehindTheEndedTurn(t *testing.T) {
	boundQuiesce(t, time.Minute)
	ended := copilotEndedJournal(t, "interrupted-then-completed")
	// The journal after the interruption is the turn that followed it.
	abort := strings.Index(ended, `"type":"abort"`)
	at := abort + strings.IndexByte(ended[abort:], '\n') + 1
	next := ended[at:]
	// The last answer's end is what completes that turn.
	last := strings.LastIndex(next, `"type":"assistant.turn_end"`)
	end := strings.LastIndexByte(next[:last], '\n') + 1
	s, write := copilotVisit(t, ended[:at], 0)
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
	waitFor(waitsForCopilotJournal)
	write(next[:end])
	waitFor(waitsForCopilotTurn)
	write(next[end:])
	if r := <-stopped; r.State != harness.NativeStopped || r.Error != "" || !strings.Contains(next, r.TurnID) {
		t.Fatalf("stop with a queued prompt: %+v", r)
	}
}

// A prompt typed just before the stop may not have reached the journal yet,
// so an earlier ended turn counts only once the input settled.
func TestCopilotStopWaitsForInputTypedJustBeforeIt(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	s, _ := copilotVisit(t, copilotEndedJournal(t, "interrupted-reply"), time.Minute)
	s.inputGeneration, s.lastInputAt = 1, time.Now()
	if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForCopilotTurn {
		t.Fatalf("stop with unsettled input: %+v", r)
	}
}

// A task's stop is its completion, so a turn that ended on an error or an
// interruption is not one: the failed task is never reported as finished.
func TestCopilotTaskNeedsACompletedTurn(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for _, fixture := range []string{"provider-error", "interrupted-reply"} {
		t.Run(fixture, func(t *testing.T) {
			s, _ := copilotVisit(t, copilotEndedJournal(t, fixture), time.Minute)
			s.config.Task = recordedTask
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForCopilotTurn {
				t.Fatalf("stop of a task whose turn did not complete: %+v", r)
			}
		})
	}
}
