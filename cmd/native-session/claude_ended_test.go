package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	waitsForClaudeTurn  = "the current Claude Code turn to finish"
	waitsForClaudeTool  = "a running Claude Code tool to finish"
	waitsForClaudeInput = "terminal input sent after the last Claude Code turn to settle"
	waitsForTranscript  = "Claude Code's transcript to settle"
	claudeStatusBusy    = "busy"
	// claudeEndedFixtures are transcripts the pinned client wrote.
	claudeEndedFixtures = "../../internal/harness/testdata/claude-2.1.348-ended/"
)

// claudeVisit is an active first visit of Claude Code a minute after its
// second prompt, with the transcript of fixture. hooks are the lifecycle hooks
// that followed that prompt. The returned function writes the client's status
// record, last changed changed ago.
func claudeVisit(t *testing.T, fixture string, hooks ...claudeHook) (
	*server, func(status string, changed time.Duration)) {
	t.Helper()
	_, home, _ := recordedHomes(t)
	data, err := os.ReadFile(claudeEndedFixtures + fixture + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var row struct{ SessionID string }
	line, _, _ := bytes.Cut(data, []byte{'\n'})
	if err = json.Unmarshal(line, &row); err != nil {
		t.Fatal(err)
	}
	path, err := harness.ClaudeProjectPath(workspace, row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Dir(filepath.Join(home, path)), filepath.Join(home, "sessions")} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(home, path), data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &server{native: startIdleNative(t), life: lifecycle{phase: phaseActive}, done: make(chan struct{}),
		config: config{Harness: harness.NativeClaude, RolloutMaxBytes: 1 << 20}}
	s.claude.id = row.SessionID
	inactive := false
	for _, h := range append([]claudeHook{{Event: claudePromptSubmit}, {Event: claudeStop, StopActive: &inactive},
		{Event: claudePromptSubmit}}, hooks...) {
		if err = s.claude.accept(h, 0); err != nil {
			t.Fatal(err)
		}
	}
	s.claude.lastPrompt = time.Now().Add(-time.Minute)
	s.claude.lastHook = s.claude.lastPrompt
	return s, func(status string, changed time.Duration) {
		record := fmt.Sprintf(`{"pid":7,"sessionId":%q,"status":%q,"statusUpdatedAt":%d}`, row.SessionID, status,
			time.Now().Add(-changed).UnixMilli())
		if err := os.WriteFile(filepath.Join(home, "sessions", "7.json"), []byte(record), 0o600); err != nil {
			t.Error(err)
		}
	}
}

var (
	claudeBashStarted = claudeHook{Event: claudePreTool, ToolID: "toolu_fixture", ToolName: claudeBash}
	claudeTurnRefused = claudeHook{Event: claudeStopFailure}
)

// Claude Code whose last turn ended without completing is idle: a stop ends
// it and keeps the conversation, rather than waiting for a turn that is over.
// Claude Code reports no hook for an interruption, so the tool it stopped
// still looks like it is running to the lifecycle.
func TestClaudeStopsAfterATurnThatEndedWithoutCompleting(t *testing.T) {
	for fixture, hooks := range map[string][]claudeHook{
		"provider-error":            {claudeTurnRefused},
		"interrupted-reply":         nil,
		"interrupted-tool":          {claudeBashStarted},
		"interrupted-before-output": nil,
		// The queued prompt reported itself during the failed turn.
		"queued-then-refused": {{Event: claudePromptSubmit}, claudeTurnRefused},
	} {
		t.Run(fixture, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			s, status := claudeVisit(t, fixture, hooks...)
			status(claudeStatusIdle, 30*time.Second)
			r := s.quiesce()
			if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != s.claude.id || r.TurnID == "" ||
				r.Turnless || r.Exit == nil || r.Exit.Reason != string(nativepty.ForcedStop) {
				t.Fatalf("stop after an ended turn: %+v, exit %+v", r, r.Exit)
			}
		})
	}
}

// Nothing but the client's own record of being idle since the last prompt
// ends a turn without a Stop. A turn still running, one being retried and one
// the user interrupted before any output have the same transcript.
func TestClaudeStopWaitsForARunningTurn(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for name, tc := range map[string]struct {
		fixture string
		hooks   []claudeHook
		status  string
		changed time.Duration
		waiting string
	}{
		"running or retrying": {"interrupted-before-output", nil, claudeStatusBusy, 30 * time.Second, waitsForClaudeTurn},
		"no status record":    {"interrupted-before-output", nil, "", 0, waitsForClaudeTurn},
		"idle only before the prompt": {"interrupted-before-output", nil, claudeStatusIdle, 2 * time.Minute,
			waitsForClaudeTurn},
		"idle just now":  {"interrupted-reply", nil, claudeStatusIdle, 0, waitsForClaudeTurn},
		"unknown status": {"interrupted-reply", nil, "waiting", 30 * time.Second, waitsForClaudeTurn},
		"running tool": {"running-tool", []claudeHook{claudeBashStarted}, claudeStatusBusy, 30 * time.Second,
			waitsForClaudeTool},
		// The record and the transcript disagree, so the stop waits.
		"unresolved tool": {"running-tool", []claudeHook{claudeBashStarted}, claudeStatusIdle, 30 * time.Second,
			waitsForTranscript},
		"retry after a failed turn": {"provider-error", []claudeHook{claudeTurnRefused, {Event: claudePromptSubmit}},
			claudeStatusBusy, 30 * time.Second, waitsForClaudeTurn},
	} {
		t.Run(name, func(t *testing.T) {
			s, status := claudeVisit(t, tc.fixture, tc.hooks...)
			if tc.status != "" {
				status(tc.status, tc.changed)
			}
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != tc.waiting {
				t.Fatalf("stop during a running turn: %+v", r)
			}
			select {
			case <-s.native.Done():
				t.Fatal("the stop ended Claude Code during its turn")
			default:
			}
		})
	}
}

// A status record caught while Claude Code rewrites it, or one of two for the
// conversation, proves nothing.
func TestClaudeStopWaitsForAReadableStatusRecord(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for name, files := range map[string]map[string]string{
		"being written": {"7.json": ""},
		"ambiguous":     {"8.json": "same"},
	} {
		t.Run(name, func(t *testing.T) {
			s, status := claudeVisit(t, "interrupted-reply")
			status(claudeStatusIdle, 30*time.Second)
			for file, content := range files {
				if content != "" {
					content = fmt.Sprintf(`{"sessionId":%q,"status":"idle","statusUpdatedAt":%d}`, s.claude.id,
						time.Now().Add(-30*time.Second).UnixMilli())
				}
				if err := os.WriteFile(filepath.Join(claudeHome, "sessions", file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForClaudeTurn {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// Claude Code starts a prompt queued behind a turn with no further hook, so
// after the turn's Stop only its status shows the queued one running.
func TestClaudeStopWaitsForAPromptQueuedBehindACompletedTurn(t *testing.T) {
	inactive := false
	s, status := claudeVisit(t, "interrupted-then-completed", claudeHook{Event: claudePromptSubmit},
		claudeHook{Event: claudeStop, StopActive: &inactive})
	boundQuiesce(t, time.Minute)
	status(claudeStatusBusy, 0)
	stopped := make(chan response, 1)
	go func() { stopped <- s.quiesce() }()
	if !testutil.Eventually(30*time.Second, func() bool {
		s.mu.Lock()
		gated := s.life.phase == phaseGated
		s.mu.Unlock()
		return gated && s.waitingFor() == waitsForClaudeTurn
	}) {
		t.Error("the stop does not wait for the queued turn")
	}
	status(claudeStatusIdle, 0)
	if r := <-stopped; r.State != harness.NativeStopped || r.Error != "" {
		t.Fatalf("stop after the queued turn: %+v", r)
	}
}

// A first visit whose turn failed has nothing to keep only once no prompt
// queued behind that turn is running.
func TestClaudeFailedFirstTurnWithAQueuedPromptIsNotTurnless(t *testing.T) {
	c := claudeLifecycle{}
	for _, event := range []string{claudePromptSubmit, claudePromptSubmit, claudeStopFailure} {
		if err := c.accept(claudeHook{Event: event}, 1); err != nil {
			t.Fatal(err)
		}
	}
	if s := (&server{claude: c}); s.claudeTurnless() {
		t.Fatal("a queued prompt's turn counted as turnless")
	}
	if err := c.accept(claudeTurnRefused, 1); err != nil {
		t.Fatal(err)
	}
	if s := (&server{claude: c}); !s.claudeTurnless() {
		t.Fatal("two failed turns are not turnless")
	}
}

// A prompt typed just before the stop may not have reported itself yet, so an
// ended turn counts only once the input settled.
func TestClaudeStopWaitsForInputTypedJustBeforeIt(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	s, status := claudeVisit(t, "interrupted-reply")
	status(claudeStatusIdle, 30*time.Second)
	s.inputGeneration, s.lastInputAt = 1, time.Now()
	if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForClaudeInput {
		t.Fatalf("stop with unsettled input: %+v", r)
	}
}

// A task's stop is its completion, so a turn that ended on an error or an
// interruption is not one: the failed task is never reported as finished.
func TestClaudeTaskNeedsACompletedTurn(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for fixture, hooks := range map[string][]claudeHook{
		"provider-error": {claudeTurnRefused}, "interrupted-reply": nil} {
		t.Run(fixture, func(t *testing.T) {
			s, status := claudeVisit(t, fixture, hooks...)
			status(claudeStatusIdle, 30*time.Second)
			s.config.Task, s.claude.taskTurn = recordedTask, true
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForClaudeTurn {
				t.Fatalf("stop of a task whose turn did not complete: %+v", r)
			}
		})
	}
}
