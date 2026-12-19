package harness

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// claudeInventedRows are rows no client writes, in every shape a later one
// might add: no type, an unknown one, and known types with unknown details.
func claudeInventedRows(id string) map[string]string {
	const uuid = `"uuid":"5bd0f1f2-6c5f-4c8e-9f0e-5d9f1a2b3c4d","parentUuid":"00000000-0000-4000-8000-000000000000"`
	return map[string]string{
		"unknown type":       `{"type":"hologram","sessionId":"` + id + `","payload":{"deep":[1,2]}}`,
		"unknown on chain":   `{"type":"hologram",` + uuid + `,"sessionId":"` + id + `","message":"a string"}`,
		"no type":            `{"note":"x"}`,
		"type not a string":  `{"type":7,"sessionId":["` + id + `"]}`,
		"other conversation": `{"type":"hologram","sessionId":"00000000-0000-4000-8000-000000000000"}`,
		"unknown system":     `{"type":"system","subtype":"hologram",` + uuid + `,"sessionId":"` + id + `"}`,
		"local command": `{"type":"system","subtype":"local_command",` + uuid + `,"sessionId":"` + id +
			`","content":"<command-name>/rename</command-name>"}`,
		"unknown attachment": `{"type":"attachment","attachment":{"type":"hologram"},` + uuid + `,"sessionId":"` + id + `"}`,
		"attachment text":    `{"type":"attachment","attachment":"hologram","sessionId":"` + id + `"}`,
		"unknown metadata":   `{"type":"mode","mode":"plan","sessionId":"` + id + `"}`,
		"unknown queue":      `{"type":"queue-operation","operation":"defer","sessionId":"` + id + `"}`,
		"command output": `{"type":"user","isMeta":true,` + uuid + `,"sessionId":"` + id +
			`","message":{"role":"user","content":"<local-command-caveat>"}}`,
		"slash command": `{"type":"user","rowSource":"local",` + uuid + `,"sessionId":"` + id +
			`","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`,
		"compaction summary": `{"type":"user","isCompactSummary":true,` + uuid + `,"sessionId":"` + id +
			`","message":{"role":"user","content":"This session is being continued"}}`,
		"subagent tool": `{"type":"assistant","isSidechain":true,` + uuid + `,"sessionId":"` + id +
			`","message":{"role":"assistant","id":"msg_side","content":[{"type":"tool_use","id":"side"}]}}`,
	}
}

// A row that is no evidence about the last turn changes nothing a stop, a
// checkpoint or an answer depends on, wherever it lands: the turn is still
// ended or unfinished, completed or not, as it was without it.
func TestClaudeInventedRowsChangeNothingAnywhere(t *testing.T) {
	for _, fixture := range []string{"interrupted-then-completed", "interrupted-tool", "interrupted-parallel-tools",
		"provider-error-after-tool", "interrupted-before-output", "queued-joins-turn", "running-tool",
		"remote-control-after-turn"} {
		state := claudeEndedFixture(t, fixture)
		want, wantErr := ReadClaudeTurn(state, 1<<20)
		lines := bytes.SplitAfter(bytes.TrimSuffix(state.Transcript, []byte{'\n'}), []byte{'\n'})
		lines[len(lines)-1] = append(lines[len(lines)-1:][0], '\n')
		for name, row := range claudeInventedRows(state.ThreadID) {
			t.Run(fixture+"/"+name, func(t *testing.T) {
				for at := range len(lines) + 1 {
					changed := state
					changed.Transcript = bytes.Join([][]byte{bytes.Join(lines[:at], nil), []byte(row + "\n"),
						bytes.Join(lines[at:], nil)}, nil)
					got, err := ReadClaudeTurn(changed, 1<<20)
					if !errors.Is(err, wantErr) || got != want {
						t.Fatalf("with the row at line %d: %+v, %v; want %+v, %v", at+1, got, err, want, wantErr)
					}
				}
			})
		}
	}
}

// Every whole prefix of a transcript is one a live observer can read. None
// that ends within a turn reads as a completed one, whatever rows follow it,
// and a half-written last line is never read at all.
func TestClaudeUnfinishedTurnNeverReadsAsCompleted(t *testing.T) {
	state := claudeEndedFixture(t, "provider-error-after-tool")
	var rows []byte
	pending, prompts := false, 0
	for line := range bytes.Lines(state.Transcript) {
		half := state
		half.Transcript = append(bytes.Clone(rows), line[:len(line)-1]...)
		if _, err := ReadClaudeTurn(half, 1<<20); err == nil {
			t.Fatalf("half-written line accepted: %.120s", line)
		}
		rows = append(rows, line...)
		conversation := !bytes.Contains(line, []byte(`"isMeta":true`)) && bytes.Contains(line, []byte(`"parentUuid"`))
		switch text := string(line); {
		case conversation && strings.Contains(text, `"type":"tool_use"`):
			pending = true
		case conversation && strings.Contains(text, `"type":"tool_result"`):
			pending = false
		case conversation && strings.Contains(text, `"promptId"`) && strings.Contains(text, `"type":"user"`):
			prompts++
		}
		for name, extra := range claudeInventedRows(state.ThreadID) {
			prefix := state
			prefix.Transcript = append(bytes.Clone(rows), extra+"\n"...)
			turn, err := ReadClaudeTurn(prefix, 1<<20)
			if pending && !errors.Is(err, ErrClaudeUnsettled) {
				t.Fatalf("running tool with %s after it: %+v, %v", name, turn, err)
			}
			if prompts > 1 && err == nil && turn.Completed {
				t.Fatalf("turn that never completed, with %s after it: %+v", name, turn)
			}
		}
	}
	if prompts < 2 {
		t.Fatalf("the fixture has %d prompts", prompts)
	}
}

// A prompt taken from the queue whose own row has not arrived starts another
// turn: the one before is no longer the last, and its answer still stands.
func TestClaudeDequeuedPromptIsNotCompleted(t *testing.T) {
	state := claudeEndedFixture(t, "interrupted-then-completed")
	row := func(operation string) string {
		return `{"type":"queue-operation","operation":"` + operation + `","sessionId":"` + state.ThreadID + "\"}\n"
	}
	state.Transcript = append(state.Transcript, row("enqueue")...)
	if turn, err := ReadClaudeTurn(state, 1<<20); err != nil || !turn.Completed || turn.Recorded {
		t.Fatalf("with a prompt queued: %+v, %v", turn, err)
	}
	state.Transcript = append(state.Transcript, row("dequeue")...)
	if turn, err := ReadClaudeTurn(state, 1<<20); err != nil || turn.Completed || turn.Recorded {
		t.Fatalf("with the prompt taken: %+v, %v", turn, err)
	}
	if text, err := state.FinalText(1 << 20); err != nil || text != "ANSWER_TO_PROMPT_THREE" {
		t.Fatalf("final text %q, %v", text, err)
	}
}

// Straight after /clear the new conversation holds only the command, so it is
// nothing to keep or restore.
func TestClaudeClearedConversationHasNoMessage(t *testing.T) {
	state := claudeEndedFixture(t, "interrupted-before-output")
	rows := claudeInventedRows(state.ThreadID)
	state.Transcript = []byte(rows["command output"] + "\n" + rows["slash command"] + "\n" + rows["local command"] + "\n")
	if _, err := ReadClaudeTurn(state, 1<<20); !errors.Is(err, ErrClaudeNoMessage) {
		t.Fatal(err)
	}
	if err := RestoreClaudeState(testutil.PrivateDir(t), state.Workspace, state, 1<<20); err == nil {
		t.Fatal("restored a conversation with no message")
	}
}
