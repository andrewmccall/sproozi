package harness

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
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
	// InterruptedTurn is the final turn when a deadline stopped it before
	// Copilot recorded its end (UnendedTurn).
	InterruptedTurn string `json:",omitempty"`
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
	return captureCopilotState(home, threadID, "", maxBytes)
}

func captureCopilotState(home, threadID string, unended UnendedTurn, maxBytes int64) (CopilotState, error) {
	data, err := readCopilotEvents(home, threadID, maxBytes)
	if err != nil {
		return CopilotState{}, err
	}
	state := CopilotState{ThreadID: threadID, Events: stoppedJournal(data)}
	o, err := readCopilotJournal(state, maxBytes)
	if err == nil && !o.ended() && unended.accepts(o.begun) {
		state.InterruptedTurn = o.begun
	}
	if _, _, err = EndedCopilotTurn(state, maxBytes); err != nil {
		return CopilotState{}, refusedState(err)
	}
	return state, nil
}

// captureCopilot is Copilot's Harness.CaptureState; the journal's path does
// not depend on the workspace.
func captureCopilot(home, _, threadID string, unended UnendedTurn, maxBytes int64) (ConversationState, error) {
	return capturedState(captureCopilotState(home, threadID, unended, maxBytes))
}

// Interrupted is the turn a deadline stopped before Copilot recorded its end.
func (s CopilotState) Interrupted() string { return s.InterruptedTurn }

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
	if !o.ended() && !s.interrupts(o) {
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
	if !info.Mode().IsRegular() {
		return nil, refusedState(errors.New("unsafe Copilot session journal"))
	}
	if info.Size() > maxBytes {
		return nil, refusedState(ErrStateTooLarge)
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
		return nil, refusedState(ErrStateTooLarge)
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
// Every tool execution must have finished, or been aborted, including a "!"
// command's. The journal must start this session. Every other event, and how
// events are linked, is opaque history.
//
// A fork's journal begins with the events of the session it continues, dated
// before its own start. What was still running there runs on in that session
// only, so it counts as cut short here.
func EndedCopilotTurn(state CopilotState, maxBytes int64) (turn string, completed bool, err error) {
	o, err := readCopilotJournal(state, maxBytes)
	if err != nil {
		return "", false, err
	}
	if state.interrupts(o) {
		return o.begun, false, nil
	}
	if !o.ended() {
		return "", false, ErrCopilotTurnIncomplete
	}
	if o.completed != "" {
		return o.completed, true, nil
	}
	return o.failed, false, nil
}

// interrupts reports that the journal's final turn, which has no end, is the
// one a deadline stopped.
func (s CopilotState) interrupts(o *copilotObserver) bool {
	return !o.ended() && o.begun != "" && o.begun == s.InterruptedTurn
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
	o.endCopied()
	return o, nil
}

// CopilotIdle reports that nothing runs in a session: no turn, tool or "!"
// command. It may have no prompt yet.
func CopilotIdle(state CopilotState, maxBytes int64) bool {
	o, err := readCopilotJournal(state, maxBytes)
	return err == nil && o.idle()
}

// CopilotTailIdle is CopilotIdle for a journal that can't be read whole, as it
// is larger than maxBytes or damaged: nothing runs as far as its end shows.
func CopilotTailIdle(home, threadID string, maxBytes int64) bool {
	relative, err := CopilotEventsPath(threadID)
	if err != nil {
		return false
	}
	file, err := os.Open(filepath.Join(home, filepath.FromSlash(relative)))
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false
	}
	from := max(0, info.Size()-maxBytes)
	data, err := io.ReadAll(io.NewSectionReader(file, from, maxBytes))
	if err != nil || !bytes.HasSuffix(data, []byte{'\n'}) {
		return false
	}
	if from > 0 {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	o := newCopilotObserver()
	o.started = true
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(line) != 0 {
			_ = o.accept(line, threadID)
		}
	}
	return o.idle()
}

// CopilotAsks reports a turn waiting for the person to answer the agent's
// question, which Copilot runs as a tool.
func CopilotAsks(state CopilotState, maxBytes int64) bool {
	o, err := readCopilotJournal(state, maxBytes)
	return err == nil && slices.Contains(slices.Collect(maps.Values(o.tools)), copilotAskTool)
}

// CopilotTurnless reports a journal with no conversation to keep: no prompt
// yet, or every prompt ended on an error or abort before any turn completed.
// A journal that doesn't parse is not turnless, so a stop keeps waiting for it.
func CopilotTurnless(state CopilotState, maxBytes int64) bool {
	_, turnless := followCopilotJournal(state, maxBytes)
	return turnless
}

// copilotPersonPrompt reports a user.message that a person sent, at once or
// queued, from the terminal or from elsewhere. Copilot writes the same row for
// prompts of its own: Autopilot's, a schedule's, an automation's or another
// agent's. A source this version doesn't know counts as one of those, as
// Copilot asks of readers.
func copilotPersonPrompt(data journalRow) bool {
	if data.flag("isAutopilotContinuation") || data.flag("agentAuthored") {
		return false
	}
	source := data.text("source")
	return source == "" || source == "user" ||
		// A command the person gave, whose objective Autopilot then pursues.
		strings.HasPrefix(source, "command-") || source == "autopilot-objective"
}

// CopilotPrompted reports whether a session has a conversation of its own to
// keep, and when the person last sent it a prompt, zero if that has no date. A
// fork without a prompt adds nothing to the session it continues.
func CopilotPrompted(state CopilotState, maxBytes int64) (at time.Time, prompted bool) {
	o, turnless := followCopilotJournal(state, maxBytes)
	return o.promptedAt, o.ownPrompt && !turnless
}

// followCopilotJournal follows the turns of a journal as far as it parses.
func followCopilotJournal(state CopilotState, maxBytes int64) (o *copilotObserver, turnless bool) {
	o = newCopilotObserver()
	if int64(len(state.Events)) > maxBytes {
		return o, false
	}
	whole := len(state.Events) == 0 || bytes.HasSuffix(state.Events, []byte{'\n'})
	for line := range bytes.SplitSeq(state.Events, []byte{'\n'}) {
		if len(line) != 0 && o.accept(line, state.ThreadID) != nil {
			return o, false
		}
	}
	o.endCopied()
	return o, whole && (!o.prompted && o.idle() || !o.everCompleted && o.ended() && o.failed != "")
}

// The journal events that end a main turn. The last two follow the first when
// the turn did not complete.
const (
	copilotTurnEnd = "assistant.turn_end"
	copilotError   = "session.error"
	copilotAbort   = "abort"
)

// The journal events of a tool call that started running: the model's, and a
// "!" command the user ran.
const (
	copilotToolStart = "tool.execution_start"
	copilotUserTool  = "tool.user_requested"
	// copilotAskTool is the model's tool that asks the person a question.
	copilotAskTool = "ask_user"
)

type copilotObserver struct {
	// tools maps each running tool's call ID to its name.
	tools map[string]string
	// prompted: a prompt arrived; open: a main turn started and has not
	// ended; answered: the main agent's last message requested no tools;
	// completed: the turn_end event that closed that answer.
	started, prompted, open, answered bool
	completed                         string
	// everCompleted: some turn completed; failed: the event, an error or an
	// abort, that ended the last turn.
	everCompleted bool
	failed        string
	// begun is the last event that began work: a prompt, a model turn or a
	// tool. It names a turn that has no end.
	begun string
	// answer is the main agent's last message that requested no tools, and
	// text the one that completed the last completed turn.
	answer, text string
	// began is when the session started. copied is the last event of a fork's
	// copied ones while they go on.
	began    time.Time
	copying  bool
	copiedID string
	// ownPrompt: a person's prompt came after the copied ones; promptedAt is
	// the date of the last such one.
	ownPrompt  bool
	promptedAt time.Time
}

func newCopilotObserver() *copilotObserver {
	return &copilotObserver{tools: map[string]string{}}
}

// ended: the last prompt's turn is over, completed or not.
func (o *copilotObserver) ended() bool {
	return o.prompted && o.idle()
}

// idle: nothing runs, whether or not there was a prompt.
func (o *copilotObserver) idle() bool {
	return !o.open && len(o.tools) == 0 && (!o.prompted || o.completed != "" || o.failed != "")
}

// endCopied ends the events a fork copied: a turn or tool still open in them
// belongs to the session they came from.
func (o *copilotObserver) endCopied() {
	if !o.copying {
		return
	}
	o.copying = false
	o.cutShort(o.copiedID)
}

// cutShort ends whatever still runs, at the event id: its process is another
// one, or has gone.
func (o *copilotObserver) cutShort(id string) {
	clear(o.tools)
	if !o.idle() {
		o.open, o.answered, o.completed, o.failed = false, false, "", id
	}
}

func (o *copilotObserver) accept(line []byte, threadID string) error {
	var row journalRow
	if err := json.Unmarshal(line, &row); err != nil {
		return refusedState(errors.New("malformed Copilot session journal"))
	}
	kind, data := row.text("type"), row.object("data")
	if !o.started {
		if kind != "session.start" || data.text("sessionId") != threadID {
			return refusedState(errors.New("copilot journal does not start its session"))
		}
		at, err := time.Parse(time.RFC3339, row.text("timestamp"))
		o.started, o.began, o.copying, o.copiedID = true, at, err == nil, row.text("id")
		return nil
	}
	if o.copying {
		if at, err := time.Parse(time.RFC3339, row.text("timestamp")); err == nil && at.Before(o.began) {
			o.copiedID = cmp.Or(row.text("id"), o.copiedID)
		} else {
			o.endCopied()
		}
	}
	switch kind {
	case copilotToolStart, copilotUserTool:
		o.begun = row.text("id")
		o.tools[data.text("toolCallId")] = data.text("toolName")
		return nil
	case "tool.execution_complete":
		delete(o.tools, data.text("toolCallId"))
		return nil
	case "session.resume":
		// A new process opened the session. Copilot records no end for a "!"
		// command or a model turn that the one before it left running.
		o.cutShort(row.text("id"))
		return nil
	}
	if data.text("parentToolCallId") != "" {
		// A subagent's messages are not the conversation's.
		return nil
	}
	switch kind {
	case "user.message":
		o.prompted, o.answered, o.completed, o.failed = true, false, "", ""
		o.begun = row.text("id")
		if !o.copying && copilotPersonPrompt(data) {
			o.ownPrompt = true
			o.promptedAt, _ = time.Parse(time.RFC3339, row.text("timestamp"))
		}
	case "assistant.turn_start":
		o.open, o.completed, o.failed = true, "", ""
		o.begun = row.text("id")
	case "assistant.message":
		var requests []json.RawMessage
		_ = json.Unmarshal(data["toolRequests"], &requests)
		o.answered, o.answer = len(requests) == 0, data.text("content")
	case copilotTurnEnd:
		o.open = false
		if o.answered {
			o.completed, o.everCompleted, o.text = row.text("id"), true, o.answer
		}
	case copilotAbort:
		// The user stopped the turn and its tools, which report no end.
		clear(o.tools)
		o.answered, o.completed, o.failed = false, "", row.text("id")
	case copilotError:
		o.answered, o.completed, o.failed = false, "", row.text("id")
	}
	return nil
}
