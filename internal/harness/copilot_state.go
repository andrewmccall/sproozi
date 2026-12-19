package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var copilotSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// CopilotState selects one Copilot conversation: the events journal of its
// session under session-state/. Copilot rebuilds the rest of the session
// directory, its workspace.yaml and its session-store.db index from the
// journal on resume, so nothing else is carried. Configuration, sign-in and
// instructions come from the destination's launch (ADR 0048).
type CopilotState struct {
	ThreadID string
	Events   []byte
}

// CopilotEventsPath is the journal of a session, relative to COPILOT_HOME.
func CopilotEventsPath(threadID string) (string, error) {
	if !copilotSessionID.MatchString(threadID) {
		return "", errors.New("invalid Copilot session selection")
	}
	return "session-state/" + threadID + "/events.jsonl", nil
}

// CaptureCopilotState reads the session's journal after the caller has
// stopped every native writer, and checks that its last turn ended. A
// final row the stopped writer did not finish is left out (stoppedJournal).
func CaptureCopilotState(home, threadID string, maxBytes int64) (CopilotState, error) {
	data, err := readCopilotEvents(home, threadID, maxBytes)
	if err != nil {
		return CopilotState{}, err
	}
	state := CopilotState{ThreadID: threadID, Events: stoppedJournal(data)}
	if _, _, err = EndedCopilotTurn(state, maxBytes); err != nil {
		return CopilotState{}, refusedState(err)
	}
	return state, nil
}

// captureCopilot is Copilot's Harness.CaptureState; the journal's path does
// not depend on the workspace.
func captureCopilot(home, _, threadID string, maxBytes int64) (ConversationState, error) {
	return capturedState(CaptureCopilotState(home, threadID, maxBytes))
}

// Kind is NativeCopilot.
func (s CopilotState) Kind() NativeKind { return NativeCopilot }

// Thread is the harness conversation ID (`threadId`).
func (s CopilotState) Thread() string { return s.ThreadID }

// Size is the journal's length.
func (s CopilotState) Size() int { return len(s.Events) }

// FinalTurn is EndedCopilotTurn's turn, completed or not: Copilot resumes
// both.
func (s CopilotState) FinalTurn(maxBytes int64) (string, error) {
	turn, _, err := EndedCopilotTurn(s, maxBytes)
	return turn, err
}

// Restore is RestoreCopilotState; the journal's path does not depend on the
// workspace.
func (s CopilotState) Restore(home, _ string, maxBytes int64) error {
	return RestoreCopilotState(home, s, maxBytes)
}

// ValidateContinuity compares no evidence: the supervisor writes
// copilot-instructions.md afresh at each launch. Copilot adds that file to
// its system prompt (ADR 0048), and its journal records the first turn's
// system.message; whether the instructions appear there has not been
// checked, and nothing reads them. checkpoint.ValidateContinuity checks the
// digest's form.
func (s CopilotState) ValidateContinuity(string, int64) error { return nil }

// FinalText is the answer of the last completed turn: the main agent's
// message that requested no tools. A turn that failed gave none.
func (s CopilotState) FinalText(maxBytes int64) (string, error) {
	o, err := readCopilotJournal(s, maxBytes)
	if err != nil {
		return "", err
	}
	if !o.ended() {
		return "", ErrCopilotTurnIncomplete
	}
	return o.text, nil
}

// ReadCopilotState reads a live session's journal for observation, without
// requiring a completed turn.
func ReadCopilotState(home, threadID string, maxBytes int64) (CopilotState, error) {
	data, err := readCopilotEvents(home, threadID, maxBytes)
	return CopilotState{ThreadID: threadID, Events: data}, err
}

func readCopilotEvents(home, threadID string, maxBytes int64) ([]byte, error) {
	relative, err := CopilotEventsPath(threadID)
	if err != nil || maxBytes <= 0 {
		return nil, errors.New("invalid Copilot checkpoint selection")
	}
	if err = stateDirectories(home, filepath.Dir(relative), false, copilotUnsafeDirectory); err != nil {
		return nil, err
	}
	name := filepath.Join(home, filepath.FromSlash(relative))
	info, err := os.Lstat(name)
	if err != nil {
		return nil, stateFileError(err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, refusedState(errors.New("unsafe or oversized Copilot session journal"))
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, stateFileError(err)
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxBytes+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return nil, stateFileError(errors.Join(readErr, closeErr))
	}
	if int64(len(data)) > maxBytes {
		return nil, refusedState(errors.New("unsafe or oversized Copilot session journal"))
	}
	return data, nil
}

// RestoreCopilotState publishes the same journal bytes at the destination's
// session path. An existing journal is never overwritten.
func RestoreCopilotState(home string, state CopilotState, maxBytes int64) error {
	if _, _, err := EndedCopilotTurn(state, maxBytes); err != nil {
		return err
	}
	relative, err := CopilotEventsPath(state.ThreadID)
	if err != nil {
		return err
	}
	if err = stateDirectories(home, filepath.Dir(relative), true, copilotUnsafeDirectory); err != nil {
		return err
	}
	return writeStateFile(filepath.Join(home, filepath.FromSlash(relative)), state.Events)
}

// copilotUnsafeDirectory refuses a link or non-directory on the journal's
// path.
const copilotUnsafeDirectory = "unsafe Copilot native directory"

type copilotEvent struct {
	ID       string          `json:"id"`
	ParentID *string         `json:"parentId"`
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data"`
}

type copilotData struct {
	SessionID        string            `json:"sessionId"`
	ParentToolCallID string            `json:"parentToolCallId"`
	ToolCallID       string            `json:"toolCallId"`
	ToolRequests     []json.RawMessage `json:"toolRequests"`
	Content          string            `json:"content"`
}

// ErrCopilotTurnIncomplete reports a journal whose last turn has not ended:
// no prompt yet, or a model turn or tool still running.
var ErrCopilotTurnIncomplete = errors.New("copilot session has no ended turn")

// EndedCopilotTurn returns the ID of the event that ended the journal's last
// turn, and whether that turn completed. A completed turn ends with the main
// agent's final assistant.turn_end after its last prompt, following an answer
// that requested no tools. One that did not ends with a session.error, which
// Copilot writes only once it stops retrying, or with the abort of a user's
// interruption, each after its assistant.turn_end. A turn with neither is
// still running. Copilot resumes both kinds (ADR 0035). When the user
// interrupts a turn before any of its reply, Copilot instead takes the prompt
// back out of the journal, which then ends at the turn before.
//
// Every tool execution must have finished, or been aborted. Each event must
// name an earlier event as its parent, and the journal must start this
// session. Other event types stay opaque history.
func EndedCopilotTurn(state CopilotState, maxBytes int64) (turn string, completed bool, err error) {
	o, err := readCopilotJournal(state, maxBytes)
	if err != nil {
		return "", false, err
	}
	if !o.ended() {
		return "", false, ErrCopilotTurnIncomplete
	}
	if o.completed != "" {
		return o.completed, true, nil
	}
	return o.failed, false, nil
}

// readCopilotJournal validates the journal's events and follows its turns.
func readCopilotJournal(state CopilotState, maxBytes int64) (*copilotObserver, error) {
	if !copilotSessionID.MatchString(state.ThreadID) || maxBytes <= 0 || len(state.Events) == 0 ||
		int64(len(state.Events)) > maxBytes || !bytes.HasSuffix(state.Events, []byte{'\n'}) {
		return nil, errors.New("invalid or oversized Copilot checkpoint")
	}
	o := newCopilotObserver()
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		if err := o.accept(line, state.ThreadID); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// CopilotTurnless reports a journal with no conversation to keep: no prompt
// yet, or every prompt ended on an error or abort before any turn completed.
// A journal that doesn't parse is not turnless, so a stop keeps waiting for it.
func CopilotTurnless(state CopilotState, maxBytes int64) bool {
	if int64(len(state.Events)) > maxBytes || len(state.Events) != 0 && !bytes.HasSuffix(state.Events, []byte{'\n'}) {
		return false
	}
	o := newCopilotObserver()
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		if len(line) != 0 && o.accept(line, state.ThreadID) != nil {
			return false
		}
	}
	return !o.prompted || !o.everCompleted && o.ended() && o.failed != ""
}

// The journal events that end a main turn. The last two follow the first when
// the turn did not complete.
const (
	copilotTurnEnd = "assistant.turn_end"
	copilotError   = "session.error"
	copilotAbort   = "abort"
)

// copilotToolStart is the journal event of a tool call that started running.
const copilotToolStart = "tool.execution_start"

type copilotObserver struct {
	seen map[string]bool
	// tools holds each running tool's call ID, and aborted those an abort
	// stopped.
	tools, aborted map[string]bool
	// prompted: a prompt arrived; open: a main turn started and has not
	// ended; answered: the main agent's last message requested no tools;
	// completed: the turn_end event that closed that answer.
	started, prompted, open, answered bool
	completed                         string
	// everCompleted: some turn completed; failed: the event, an error or an
	// abort, that ended the last turn.
	everCompleted bool
	failed        string
	// answer is the main agent's last message that requested no tools, and
	// text the one that completed the last completed turn.
	answer, text string
}

func newCopilotObserver() *copilotObserver {
	return &copilotObserver{seen: map[string]bool{}, tools: map[string]bool{}, aborted: map[string]bool{}}
}

// ended: the last prompt's turn is over, completed or not.
func (o *copilotObserver) ended() bool {
	return o.prompted && !o.open && len(o.tools) == 0 && (o.completed != "" || o.failed != "")
}

func (o *copilotObserver) accept(line []byte, threadID string) error {
	var e copilotEvent
	if err := json.Unmarshal(line, &e); err != nil || e.ID == "" || e.Type == "" || o.seen[e.ID] {
		return errors.New("invalid Copilot session event")
	}
	if !o.started {
		if e.ParentID != nil || e.Type != "session.start" {
			return errors.New("copilot journal does not start its session")
		}
	} else if e.ParentID == nil || !o.seen[*e.ParentID] {
		return errors.New("copilot session event has no earlier parent")
	}
	o.seen[e.ID] = true
	var d copilotData
	if len(e.Data) != 0 {
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return errors.New("invalid Copilot session event data")
		}
	}
	main := d.ParentToolCallID == ""
	switch e.Type {
	case "session.start":
		if o.started || d.SessionID != threadID {
			return errors.New("copilot journal belongs to another session")
		}
		o.started = true
	case "user.message":
		if main {
			o.prompted, o.answered, o.completed, o.failed = true, false, "", ""
		}
	case "assistant.turn_start":
		if main {
			o.open, o.completed, o.failed = true, "", ""
		}
	case "assistant.message":
		if main {
			o.answered, o.answer = len(d.ToolRequests) == 0, d.Content
		}
	case copilotTurnEnd:
		if main {
			o.open = false
			if o.answered {
				o.completed, o.everCompleted, o.text = e.ID, true, o.answer
			}
		}
	case copilotToolStart, "tool.execution_complete":
		return o.acceptTool(d.ToolCallID, e.Type == copilotToolStart)
	case copilotAbort:
		// The user stopped the turn and its tools, which report no end.
		for id := range o.tools {
			delete(o.tools, id)
			o.aborted[id] = true
		}
		o.answered, o.completed, o.failed = false, "", e.ID
	case copilotError:
		o.answered, o.completed, o.failed = false, "", e.ID
	}
	return nil
}

// acceptTool records that a tool's call started or ended. One an abort stopped
// may still report its end.
func (o *copilotObserver) acceptTool(call string, started bool) error {
	switch {
	case started && call == "":
		return errors.New("copilot tool execution has no call ID")
	case started:
		o.tools[call] = true
	case o.aborted[call]:
		delete(o.aborted, call)
	case !o.tools[call]:
		return errors.New("unmatched Copilot tool completion")
	default:
		delete(o.tools, call)
	}
	return nil
}
