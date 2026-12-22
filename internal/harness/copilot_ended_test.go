package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// completedCopilotTurn is EndedCopilotTurn's turn when it completed, and
// ErrCopilotTurnIncomplete for one that did not.
func completedCopilotTurn(state CopilotState, maxBytes int64) (string, error) {
	turn, completed, err := EndedCopilotTurn(state, maxBytes)
	if err == nil && !completed {
		return "", ErrCopilotTurnIncomplete
	}
	return turn, err
}

// copilotEndedFixture is a journal the pinned Copilot 1.0.127 wrote against a
// loopback provider, with the data of its system, usage and model events left
// out.
func copilotEndedFixture(t *testing.T, name string) CopilotState {
	t.Helper()
	state := copilotFixture(t, "1.0.127-ended/"+name+".jsonl", "")
	var start struct {
		Data struct {
			SessionID string `json:"sessionId"`
		} `json:"data"`
	}
	line, _, _ := bytes.Cut(state.Events, []byte{'\n'})
	if err := json.Unmarshal(line, &start); err != nil {
		t.Fatal(err)
	}
	state.ThreadID = start.Data.SessionID
	return state
}

// copilotEvents are the types of the journal's events and their IDs.
func copilotEvents(state CopilotState) (types, ids []string) {
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		var e journalRow
		if json.Unmarshal(line, &e) == nil {
			types, ids = append(types, e.text("type")), append(ids, e.text("id"))
		}
	}
	return types, ids
}

// Every way the pinned client ends a turn leaves a conversation that can be
// kept: captured, restored and, unless its last turn completed, read as the
// answer of the turn before.
func TestCopilotKeepsAConversationHoweverItsLastTurnEnded(t *testing.T) {
	const one, three = "ANSWER_TO_PROMPT_ONE", "ANSWER_TO_PROMPT_THREE"
	for name, want := range map[string]struct{ end, text string }{
		"interrupted-reply":         {copilotAbort, one},
		"interrupted-tool":          {copilotAbort, one},
		"interrupted-first-turn":    {copilotAbort, ""},
		"provider-error":            {copilotError, one},
		"provider-error-after-tool": {copilotError, one},
		// Copilot takes the interrupted prompt back out of the journal.
		"interrupted-before-output":  {copilotTurnEnd, one},
		"queued-then-interrupted":    {copilotTurnEnd, three},
		"interrupted-then-completed": {copilotTurnEnd, three},
	} {
		t.Run(name, func(t *testing.T) {
			state := copilotEndedFixture(t, name)
			types, ids := copilotEvents(state)
			last := ""
			for n, kind := range types {
				if kind == want.end {
					last = ids[n]
				}
			}
			turn, completed, err := EndedCopilotTurn(state, 1<<20)
			if err != nil || turn == "" || turn != last || completed != (want.end == copilotTurnEnd) {
				t.Fatalf("final turn %q, completed %v, %v; want the last %s %q", turn, completed, err, want.end, last)
			}
			if text, err := state.FinalText(1 << 20); err != nil || text != want.text {
				t.Fatalf("final text %q, %v; want %q", text, err, want.text)
			}
			if turnless := CopilotTurnless(state, 1<<20); turnless != (name == "interrupted-first-turn") {
				t.Fatalf("turnless %v", turnless)
			}
			home := testutil.PrivateDir(t)
			name, err := CopilotEventsPath(state.ThreadID)
			if err == nil {
				err = testutil.WriteUnder(home, name, state.Events)
			}
			if err != nil {
				t.Fatal(err)
			}
			captured, err := CaptureCopilotState(home, state.ThreadID, 1<<20)
			if err != nil || !bytes.Equal(captured.Events, state.Events) {
				t.Fatalf("capture: %v", err)
			}
		})
	}
}

// Copilot writes nothing while it retries a refused call, so a journal shows
// the turn as running until the error row. Every prefix of a journal is a
// moment a live observer can see.
func TestCopilotTurnEndsOnlyAtItsErrorOrAbort(t *testing.T) {
	for _, name := range []string{"interrupted-reply", "interrupted-tool", "provider-error", "provider-error-after-tool"} {
		t.Run(name, func(t *testing.T) {
			state := copilotEndedFixture(t, name)
			lines := bytes.SplitAfter(state.Events, []byte{'\n'})
			prompts := 0
			for n, kind := range func() []string { types, _ := copilotEvents(state); return types }() {
				if kind == "user.message" {
					prompts++
				}
				if prompts < 2 {
					continue
				}
				prefix := CopilotState{ThreadID: state.ThreadID, Events: bytes.Join(lines[:n+1], nil)}
				_, _, err := EndedCopilotTurn(prefix, 1<<20)
				if end := kind == copilotAbort || kind == copilotError; end != (err == nil) {
					t.Fatalf("ended after %s: %v", kind, err)
				}
			}
			if prompts != 2 {
				t.Fatalf("the fixture has %d prompts", prompts)
			}
		})
	}
	for _, name := range []string{"retrying", "running-tool"} {
		if _, _, err := EndedCopilotTurn(copilotEndedFixture(t, name), 1<<20); !errors.Is(err, ErrCopilotTurnIncomplete) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// An abort ends the turn's tools. One that reports its end afterwards is
// accepted, however often, and a turn after the abort is followed as any other.
func TestCopilotAbortedToolMayStillReportItsEnd(t *testing.T) {
	state := copilotEndedFixture(t, "interrupted-tool")
	types, ids := copilotEvents(state)
	last := ids[len(types)-1]
	var call struct {
		Data struct {
			ToolCallID string `json:"toolCallId"`
		} `json:"data"`
	}
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		if bytes.Contains(line, []byte(`"type":"tool.execution_start"`)) {
			if err := json.Unmarshal(line, &call); err != nil {
				t.Fatal(err)
			}
		}
	}
	event := func(id, kind string) string {
		return `{"id":"` + id + `","parentId":"` + last + `","type":"` + kind + `","data":{"toolCallId":"` +
			call.Data.ToolCallID + `"}}` + "\n"
	}
	state.Events = append(state.Events, event("late", "tool.execution_complete")...)
	if turn, completed, err := EndedCopilotTurn(state, 1<<20); err != nil || completed || turn != last {
		t.Fatalf("late tool end: %q, %v, %v", turn, completed, err)
	}
	running := state
	running.Events = append(bytes.Clone(state.Events), event("next", "assistant.turn_start")...)
	if _, _, err := EndedCopilotTurn(running, 1<<20); !errors.Is(err, ErrCopilotTurnIncomplete) {
		t.Fatalf("turn started after the abort: %v", err)
	}
	state.Events = append(state.Events, event("later", "tool.execution_complete")...)
	if turn, completed, err := EndedCopilotTurn(state, 1<<20); err != nil || completed || turn != last {
		t.Fatalf("second late tool end: %q, %v, %v", turn, completed, err)
	}
}

// A "!" command the user ran is no turn: it leaves the one before as it ended,
// and holds the stop only while it runs.
func TestCopilotShellCommandAfterATurn(t *testing.T) {
	state := copilotFixture(t, "turn.jsonl", copilotFixtureSession)
	before, _, err := EndedCopilotTurn(state, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	state.Events = append(state.Events, `{"id":"shell","type":"tool.user_requested","data":{"toolCallId":"user-one","toolName":"bash"}}`+"\n"...)
	if _, _, err = EndedCopilotTurn(state, 1<<20); !errors.Is(err, ErrCopilotTurnIncomplete) {
		t.Fatalf("with the command running: %v", err)
	}
	state.Events = append(state.Events, `{"id":"ended","type":"tool.execution_complete","data":{"toolCallId":"user-one","isUserRequested":true}}`+"\n"...)
	if turn, completed, err := EndedCopilotTurn(state, 1<<20); err != nil || !completed || turn != before {
		t.Fatalf("once the command ended: %q, %v, %v", turn, completed, err)
	}
}

// Rows of other kinds and shapes, at any position after the first, change
// nothing: which turn ended, whether it completed and its answer.
func TestCopilotRowsThatDoNotBearOnATurn(t *testing.T) {
	state := copilotFixture(t, "resumed-tool.jsonl", copilotFixtureSession)
	wantTurn, wantCompleted, err := EndedCopilotTurn(state, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want, err := state.FinalText(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(bytes.TrimSpace(state.Events), []byte{'\n'})
	lines[len(lines)-1] = append(lines[len(lines)-1], '\n')
	for _, row := range []string{
		`{"type":"session.of_a_later_release","data":{"nested":[1,{"a":null}]}}`,
		`{"id":7,"parentId":["x"],"type":{"a":1},"data":"text"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"never-started"}}`,
		`{"id":"fork","parentId":"unseen","type":"session.info","data":{"infoType":"fork"}}`,
		`{}`,
	} {
		for at := 1; at <= len(lines); at++ {
			with := state
			with.Events = bytes.Join(slices.Insert(slices.Clone(lines), at, []byte(row+"\n")), nil)
			turn, completed, err := EndedCopilotTurn(with, 1<<20)
			if err != nil || turn != wantTurn || completed != wantCompleted {
				t.Fatalf("%s at %d: %q, %v, %v", row, at, turn, completed, err)
			}
			if text, err := with.FinalText(1 << 20); err != nil || text != want {
				t.Fatalf("%s at %d: answer %q, %v", row, at, text, err)
			}
		}
	}
	cut := state
	cut.Events = append(bytes.Clone(state.Events), `{"type":"session.info"`...)
	if _, _, err = EndedCopilotTurn(cut, 1<<20); err == nil {
		t.Fatal("a half-written last row was accepted from a running client")
	}
}

// An error or an abort ends nothing while the turn it belongs to is open:
// Copilot closes the turn with assistant.turn_end.
func TestCopilotErrorInAnOpenTurnDoesNotEndIt(t *testing.T) {
	for _, kind := range []string{copilotError, copilotAbort} {
		state := copilotEndedFixture(t, "retrying")
		_, ids := copilotEvents(state)
		event := func(id, kind string) string {
			return `{"id":"` + id + `","parentId":"` + ids[len(ids)-1] + `","type":"` + kind + `","data":{}}` + "\n"
		}
		state.Events = append(state.Events, event("failure", kind)...)
		if _, _, err := EndedCopilotTurn(state, 1<<20); !errors.Is(err, ErrCopilotTurnIncomplete) {
			t.Fatalf("%s in an open turn: %v", kind, err)
		}
		state.Events = append(state.Events, event("end", copilotTurnEnd)...)
		if turn, completed, err := EndedCopilotTurn(state, 1<<20); err != nil || completed || turn != "failure" {
			t.Fatalf("%s once the turn closed: %q, %v, %v", kind, turn, completed, err)
		}
	}
}

// A tool still running keeps its turn running, even once the turn closed on an
// error. Only the tool's own end, or an abort, settles it.
func TestCopilotUnfinishedToolKeepsTheTurnRunning(t *testing.T) {
	state := copilotEndedFixture(t, "running-tool")
	_, ids := copilotEvents(state)
	var call struct {
		Type string `json:"type"`
		Data struct {
			ToolCallID string `json:"toolCallId"`
		} `json:"data"`
	}
	started := ""
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		if json.Unmarshal(line, &call) == nil && call.Type == copilotToolStart {
			started = call.Data.ToolCallID
		}
	}
	event := func(id, kind, tool string) string {
		return `{"id":"` + id + `","parentId":"` + ids[len(ids)-1] + `","type":"` + kind +
			`","data":{"toolCallId":"` + tool + `"}}` + "\n"
	}
	state.Events = append(state.Events, event("end", copilotTurnEnd, "")+event("failure", copilotError, "")...)
	if _, _, err := EndedCopilotTurn(state, 1<<20); !errors.Is(err, ErrCopilotTurnIncomplete) {
		t.Fatalf("with a tool running: %v", err)
	}
	state.Events = append(state.Events, event("done", "tool.execution_complete", started)...)
	if turn, completed, err := EndedCopilotTurn(state, 1<<20); err != nil || completed || turn != "failure" {
		t.Fatalf("once the tool ended: %q, %v, %v", turn, completed, err)
	}
}
