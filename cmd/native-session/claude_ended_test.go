package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		writeClaudeStatus(t, s.native.PID(), row.SessionID, status, changed)
	}
}

// writeClaudeStatus writes the status record of process pid, last changed
// changed ago.
func writeClaudeStatus(t *testing.T, pid int, id, status string, changed time.Duration) {
	t.Helper()
	record := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"status":%q,"statusUpdatedAt":%d}`, pid, id, status,
		time.Now().Add(-changed).UnixMilli())
	if err := os.WriteFile(claudeStatusFile(pid), []byte(record), 0o600); err != nil {
		t.Error(err)
	}
}

func claudeStatusFile(pid int) string {
	return filepath.Join(claudeHome, "sessions", fmt.Sprintf("%d.json", pid))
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

// Only a regular, bounded record of the supervised process that can be read
// says that Claude Code is idle.
func TestClaudeStopWaitsForAReadableStatusRecord(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for name, replace := range map[string]func(t *testing.T, s *server, path string){
		"being written": func(t *testing.T, _ *server, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"of a claude the agent ran": func(t *testing.T, _ *server, path string) {
			if err := os.Rename(path, claudeStatusFile(7)); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, _ *server, path string) {
			if err := os.Rename(path, path+".elsewhere"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".elsewhere", path); err != nil {
				t.Fatal(err)
			}
		},
		"a pipe nobody writes": func(t *testing.T, _ *server, path string) {
			if err := errors.Join(os.Remove(path), syscall.Mkfifo(path, 0o600)); err != nil {
				t.Fatal(err)
			}
		},
		"oversized": func(t *testing.T, _ *server, path string) {
			if err := os.Truncate(path, claudeStatusMaxBytes+1); err != nil {
				t.Fatal(err)
			}
		},
		"of no conversation": func(t *testing.T, s *server, _ string) {
			writeClaudeStatus(t, s.native.PID(), "../elsewhere", claudeStatusIdle, 30*time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, status := claudeVisit(t, "interrupted-reply")
			status(claudeStatusIdle, 30*time.Second)
			replace(t, s, claudeStatusFile(s.native.PID()))
			if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting != waitsForClaudeTurn {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// A claude the agent runs with a tool writes a record of its own in the same
// home. It neither holds the stop nor chooses the conversation.
func TestClaudeStopIgnoresAnotherProcessesStatusRecord(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	s, status := claudeVisit(t, "interrupted-reply")
	status(claudeStatusIdle, 30*time.Second)
	writeClaudeStatus(t, 7, "00000000-0000-4000-8000-000000000000", claudeStatusBusy, 0)
	if r := s.quiesce(); r.State != harness.NativeStopped || r.ThreadID != s.claude.id {
		t.Fatalf("stop: %+v", r)
	}
}

// When Claude Code's status record doesn't say whether a turn runs, because a
// dialog is open, it can't be read or it holds a word this version doesn't
// know, a turn that is recorded as ended stops only if nothing was typed since
// its prompt. A "!" command or a compaction runs without a hook or a row, so
// with anything typed the stop waits, with a reason that names the record.
func TestClaudeStopWhenItsStatusRecordDoesNotSay(t *testing.T) {
	inactive := false
	finished := []claudeHook{{Event: claudeStop, StopActive: &inactive}}
	const (
		dialog  = "Claude Code, whose open dialog hides whether a command still runs"
		unclear = "Claude Code's own status record, which does not show whether a turn is running"
	)
	queue := func(operation string) string {
		return `{"type":"queue-operation","operation":"` + operation + `"}` + "\n"
	}
	for name, tc := range map[string]struct {
		fixture, status, extra string
		hooks                  []claudeHook
		// waiting is empty for a stop that finishes.
		waiting string
	}{
		"dialog after a finished turn":     {"interrupted-then-completed", claudeStatusWaiting, "", finished, ""},
		"new word after a finished turn":   {"interrupted-then-completed", "napping", "", finished, ""},
		"unreadable after a finished turn": {"interrupted-then-completed", "", "", finished, ""},
		"dialog after a refused turn":      {"provider-error", claudeStatusWaiting, "", []claudeHook{claudeTurnRefused}, ""},
		"typed, dialog":                    {"interrupted-then-completed", claudeStatusWaiting, "", finished, dialog},
		"typed, new word":                  {"interrupted-then-completed", "napping", "", finished, unclear},
		"typed, unreadable":                {"interrupted-then-completed", "", "", finished, unclear},
		"typed, dialog after a refused turn": {"provider-error", claudeStatusWaiting, "",
			[]claudeHook{claudeTurnRefused}, dialog},
		"dialog with a prompt queued": {"interrupted-then-completed", claudeStatusWaiting, queue("enqueue"), finished,
			dialog},
		"dialog over a queued turn": {"interrupted-then-completed", claudeStatusWaiting, queue("enqueue") + queue("dequeue"),
			finished, dialog},
		"new word over a queued turn": {"interrupted-then-completed", "napping", queue("enqueue") + queue("dequeue"),
			finished, unclear},
		"dialog over a running turn": {"interrupted-then-completed", claudeStatusWaiting, "", nil, waitsForClaudeTurn},
		"dialog over a running tool": {"interrupted-then-completed", claudeStatusWaiting, "",
			[]claudeHook{claudeBashStarted}, waitsForClaudeTool},
	} {
		t.Run(name, func(t *testing.T) {
			bound := 300 * time.Millisecond
			if tc.waiting == "" {
				bound = 10 * time.Second
			}
			boundQuiesce(t, bound)
			s, status := claudeVisit(t, tc.fixture, tc.hooks...)
			s.inputGeneration = 1
			status(tc.status, 30*time.Second)
			if tc.status == "" {
				if err := os.Truncate(claudeStatusFile(s.native.PID()), 3); err != nil {
					t.Fatal(err)
				}
			}
			s.lastInputAt = s.claude.lastPrompt
			if strings.HasPrefix(name, "typed") {
				s.lastInputAt = s.lastInputAt.Add(10 * time.Second)
			}
			appendClaudeRows(t, s.claude.id, tc.extra)
			r := s.quiesce()
			if tc.waiting == "" && (r.State != harness.NativeStopped || r.ThreadID != s.claude.id) ||
				tc.waiting != "" && (r.State != harness.NativeStopping || r.Waiting != tc.waiting) {
				t.Fatalf("stop: %+v", r)
			}
			if harness.NativeWaiting(r.Waiting) != r.Waiting && r.Waiting != "" {
				t.Fatalf("the reason does not reach the person: %q", r.Waiting)
			}
		})
	}
}

// Before a stop pauses input, the supervisor reports a dialog that would hold
// it. It reports none that a stop gets past, and none for a task, which no
// person answers.
func TestClaudeReportsADialogThatWouldHoldAStop(t *testing.T) {
	inactive := false
	finished := []claudeHook{{Event: claudeStop, StopActive: &inactive}}
	for name, tc := range map[string]struct {
		status      string
		hooks       []claudeHook
		typed, task bool
		want        bool
	}{
		"menu opened after a turn": {status: claudeStatusWaiting, hooks: finished, typed: true, want: true},
		"question during a turn":   {status: claudeStatusWaiting, want: true},
		"prompt over a tool":       {status: claudeStatusWaiting, hooks: []claudeHook{claudeBashStarted}, want: true},
		"nothing typed since":      {status: claudeStatusWaiting, hooks: finished},
		"menu closed":              {status: claudeStatusIdle, hooks: finished, typed: true},
		"turn running, no dialog":  {status: claudeStatusBusy, typed: true},
		"a word this doesn't know": {status: "napping", hooks: finished, typed: true},
		"task with an open dialog": {status: claudeStatusWaiting, typed: true, task: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, status := claudeVisit(t, "interrupted-then-completed", tc.hooks...)
			status(tc.status, 30*time.Second)
			s.lastInputAt = s.claude.lastPrompt
			if tc.typed {
				s.lastInputAt = s.lastInputAt.Add(10 * time.Second)
			}
			if tc.task {
				s.config.Task = recordedTask
			}
			r := s.status()
			if r.State != harness.NativeActive || (r.Waiting != "") != tc.want {
				t.Fatalf("status: %+v", r)
			}
			if tc.want && (!strings.Contains(r.Waiting, "dialog") || harness.NativeWaiting(r.Waiting) != r.Waiting) {
				t.Fatalf("the reason does not reach the person: %q", r.Waiting)
			}
		})
	}
}

// appendClaudeRows adds rows to a conversation's transcript, which was last
// written a minute ago.
func appendClaudeRows(t *testing.T, id, rows string) {
	t.Helper()
	path, err := harness.ClaudeProjectPath(workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(claudeHome, path)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err = errors.Join(os.WriteFile(path, append(data, rows...), 0o600), os.Chtimes(path, old, old)); err != nil {
		t.Fatal(err)
	}
}

// A stop keeps the conversation the person is looking at. Straight after
// /clear that one has nothing to keep, so the one before is kept.
func TestClaudeStopKeepsTheOpenConversation(t *testing.T) {
	const opened = "5bd0f1f2-6c5f-4c8e-9f0e-5d9f1a2b3c4d"
	inactive := false
	message := func(kind, rest string) string {
		return `{"type":"` + kind + `","uuid":"` + opened + `","sessionId":"` + opened + `",` + rest + "}\n"
	}
	cleared := message("user",
		`"rowSource":"local","message":{"role":"user","content":"<command-name>/clear</command-name>"}`)
	prompt := message("user", `"message":{"role":"user","content":"next"}`)
	answer := message("assistant", `"message":{"role":"assistant","id":"msg_one","content":[{"type":"text","text":"ok"}]}`)
	running := message("assistant",
		`"message":{"role":"assistant","id":"msg_one","content":[{"type":"tool_use","id":"one"}]}`)
	for name, tc := range map[string]struct {
		rows, status string
		kept, waits  bool
	}{
		"not written yet":          {"", claudeStatusIdle, true, false},
		"cleared":                  {cleared, claudeStatusIdle, true, false},
		"cleared, dialog open":     {cleared, claudeStatusWaiting, true, false},
		"prompt with no reply":     {cleared + prompt, claudeStatusIdle, true, false},
		"answered":                 {cleared + prompt + answer, claudeStatusIdle, false, false},
		"turn running":             {cleared + prompt, claudeStatusBusy, true, true},
		"tool without a result":    {cleared + prompt + running, claudeStatusIdle, false, true},
		"half-written last answer": {cleared + prompt + answer[:len(answer)-1], claudeStatusIdle, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			bound := 10 * time.Second
			if tc.waits {
				bound = 300 * time.Millisecond
			}
			boundQuiesce(t, bound)
			s, _ := claudeVisit(t, "interrupted-then-completed", claudeHook{Event: claudeStop, StopActive: &inactive})
			s.claude.kept = s.claude.id
			appendClaudeRows(t, s.claude.id, "")
			if tc.rows != "" {
				appendClaudeRows(t, opened, tc.rows)
			}
			writeClaudeStatus(t, s.native.PID(), opened, tc.status, 30*time.Second)
			want := opened
			if tc.kept {
				want = s.claude.id
			}
			r := s.quiesce()
			if tc.waits && (r.State != harness.NativeStopping || r.Waiting == "") ||
				!tc.waits && (r.State != harness.NativeStopped || r.ThreadID != want) {
				t.Fatalf("stop: %+v, want %s", r, want)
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

// A "!" command typed before any prompt reports nothing, and a dialog over it
// hides it, so such a first visit isn't stopped as one with nothing to keep. A
// dialog nobody typed under hides nothing.
func TestClaudeDialogBeforeAPromptIsNotTurnless(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	for _, typed := range []bool{true, false} {
		_, home, _ := recordedHomes(t)
		s := quitting(t, harness.NativeClaude)
		s.threadID, s.config.ThreadID, s.config.RolloutMaxBytes = "", "", 1<<20
		record := filepath.Join(home, "sessions", fmt.Sprintf("%d.json", s.native.PID()))
		err := errors.Join(os.MkdirAll(filepath.Dir(record), 0o700), os.WriteFile(record,
			[]byte(`{"sessionId":"`+laterThread+`","status":"waiting","statusUpdatedAt":1}`), 0o600))
		if err != nil {
			t.Fatal(err)
		}
		if typed {
			s.inputGeneration, s.lastInputAt = 1, time.Now().Add(-time.Minute)
		}
		s.gate()
		s.mu.Lock()
		s.life.gatedAt = time.Now().Add(-turnlessSettle)
		s.mu.Unlock()
		if r := s.quiesce(); r.Turnless == typed || typed && !strings.Contains(r.Waiting, "dialog") {
			t.Errorf("typed %v: %+v", typed, r)
		}
	}
}
