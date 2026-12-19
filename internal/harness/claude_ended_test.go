package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// claudeLeaf is EndedClaudeTurn's row of a turn that completed, and an error
// for any other.
func claudeLeaf(state ClaudeState, maxBytes int64) (string, error) {
	row, completed, err := EndedClaudeTurn(state, maxBytes)
	if err == nil && !completed {
		return "", errors.New("claude transcript's last turn did not complete")
	}
	return row, err
}

// claudeEndedFixture is a transcript the pinned Claude Code 2.1.348 wrote
// against a loopback provider. Its request cache rows and the text of its
// context attachments are left out.
func claudeEndedFixture(t *testing.T, name string) ClaudeState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "claude-2.1.348-ended", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		SessionID string `json:"sessionId"`
	}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if json.Unmarshal(line, &row) == nil && row.SessionID != "" {
			break
		}
	}
	const workspace = "/workspace/session/workspace"
	path, err := ClaudeProjectPath(workspace, row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	return ClaudeState{ThreadID: row.SessionID, Workspace: workspace, Path: path, Transcript: data}
}

// claudeLastRow is the UUID of the transcript's last row of type kind.
func claudeLastRow(t *testing.T, state ClaudeState, kind string) (uuid string) {
	t.Helper()
	for line := range bytes.SplitSeq(state.Transcript, []byte{'\n'}) {
		var row struct{ Type, UUID string }
		if json.Unmarshal(line, &row) == nil && row.Type == kind {
			uuid = row.UUID
		}
	}
	return uuid
}

// Every way the pinned client ends a turn leaves a conversation that can be
// kept: captured, restored and, unless its last turn completed, read as the
// answer of the turn before.
func TestClaudeKeepsAConversationHoweverItsLastTurnEnded(t *testing.T) {
	const one, three = "ANSWER_TO_PROMPT_ONE", "ANSWER_TO_PROMPT_THREE"
	for name, want := range map[string]struct {
		last      string
		completed bool
		text      string
	}{
		"interrupted-reply":          {last: claudeUser, text: one},
		"interrupted-tool":           {last: claudeUser, text: one},
		"interrupted-parallel-tools": {last: claudeUser, text: one},
		"interrupted-before-output":  {last: claudeUser, text: one},
		"provider-error":             {last: claudeAssistant, text: one},
		"provider-error-after-tool":  {last: claudeAssistant, text: one},
		"cut-response":               {last: claudeAssistant, text: one},
		"queued-handed-back":         {last: claudeUser, text: one},
		"queued-then-interrupted":    {last: claudeAssistant, completed: true, text: three},
		"queued-then-refused":        {last: claudeAssistant, completed: true, text: three},
		"queued-joins-turn":          {last: claudeAssistant, completed: true, text: three},
		"interrupted-then-completed": {last: claudeAssistant, completed: true, text: three},
		// Remote control switched on before the first prompt and after a
		// turn, with a prompt from the vendor's app (ADR 0098).
		"remote-control-first":      {last: claudeAssistant, completed: true, text: "LAB_REPLY_OK"},
		"remote-control-after-turn": {last: claudeAssistant, completed: true, text: "LAB_REPLY_OK"},
		// /reload-skills before it, whose rows look like a person's prompt.
		"commands-looked-up-again": {last: claudeAssistant, completed: true, text: "STOCK_ANSWER"},
	} {
		t.Run(name, func(t *testing.T) {
			state := claudeEndedFixture(t, name)
			row, completed, err := EndedClaudeTurn(state, 1<<20)
			if err != nil || completed != want.completed || row == "" || row != claudeLastRow(t, state, want.last) {
				t.Fatalf("final turn %q, completed %v, %v; want the last %s row, completed %v",
					row, completed, err, want.last, want.completed)
			}
			if text, err := state.FinalText(1 << 20); err != nil || text != want.text {
				t.Fatalf("final text %q, %v; want %q", text, err, want.text)
			}
			home := testutil.PrivateDir(t)
			if err = RestoreClaudeState(home, state.Workspace, state, 1<<20); err != nil {
				t.Fatal(err)
			}
			captured, err := CaptureClaudeState(home, state.Workspace, state.ThreadID, 1<<20)
			if err != nil || !bytes.Equal(captured.Transcript, state.Transcript) {
				t.Fatalf("capture: %v", err)
			}
		})
	}
}

// A running tool, a prompt taken from the queue that has not started, and
// rows that only resemble an interruption hold no final turn.
func TestClaudeRefusesAnUnfinishedFinalTurn(t *testing.T) {
	const dequeue = `{"type":"queue-operation","operation":"dequeue","sessionId":"`
	replace := func(from, to string) func(*testing.T, *ClaudeState) {
		return func(t *testing.T, s *ClaudeState) {
			changed := bytes.ReplaceAll(s.Transcript, []byte(from), []byte(to))
			if bytes.Equal(changed, s.Transcript) {
				t.Fatalf("the fixture has no %s", from)
			}
			s.Transcript = changed
		}
	}
	for name, tc := range map[string]struct {
		fixture string
		change  func(*testing.T, *ClaudeState)
	}{
		"running tool": {"running-tool", func(*testing.T, *ClaudeState) {}},
		"dequeued prompt": {"provider-error", func(_ *testing.T, s *ClaudeState) {
			s.Transcript = append(s.Transcript, dequeue+s.ThreadID+"\"}\n"...)
		}},
		"unknown queue operation": {"queued-then-interrupted", replace(`"operation":"enqueue"`, `"operation":"defer"`)},
		"half-written row": {"interrupted-reply", func(_ *testing.T, s *ClaudeState) {
			s.Transcript = s.Transcript[:len(s.Transcript)-1]
		}},
		"one of two tools not interrupted": {"interrupted-parallel-tools", func(_ *testing.T, s *ClaudeState) {
			rows := bytes.SplitAfter(s.Transcript, []byte{'\n'})
			rejected := slices.IndexFunc(rows, func(row []byte) bool { return bytes.Contains(row, []byte(`"toolDenialKind"`)) })
			s.Transcript = bytes.Join(rows[:rejected+1], nil)
		}},
		"rejection without its kind": {"interrupted-tool", replace(`"toolDenialKind":"user-rejected"`, `"toolDenialKind":"other"`)},
		"rejection without its text": {"interrupted-tool", replace(`"toolUseResult":"User rejected tool use"`,
			`"toolUseResult":"Something else"`)},
	} {
		t.Run(name, func(t *testing.T) {
			state := claudeEndedFixture(t, tc.fixture)
			tc.change(t, &state)
			if row, _, err := EndedClaudeTurn(state, 1<<20); err == nil {
				t.Fatalf("unfinished turn accepted at %q", row)
			}
			if text, err := state.FinalText(1 << 20); err == nil || text != "" {
				t.Fatalf("final text %q of an unfinished turn, %v", text, err)
			}
			if err := RestoreClaudeState(testutil.PrivateDir(t), state.Workspace, state, 1<<20); err == nil {
				t.Fatal("unfinished turn restored")
			}
		})
	}
}

// A conversation whose only turn did not complete has no answer.
func TestClaudeFinalTextIsEmptyWithoutACompletedTurn(t *testing.T) {
	state := claudeEndedFixture(t, "interrupted-before-output")
	var rows []string
	for line := range strings.Lines(string(state.Transcript)) {
		rows = append(rows, line)
	}
	first := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, `"ANSWER_TO_PROMPT_ONE"`) })
	state.Transcript = []byte(strings.Join(rows[:first], ""))
	if text, err := state.FinalText(1 << 20); err != nil || text != "" {
		t.Fatalf("final text %q, %v", text, err)
	}
}
