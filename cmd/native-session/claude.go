package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/google/uuid"
)

const (
	journalUnavailable = "journal_unavailable_or_invalid"
	pendingTools       = "pending_tools"
	inputChanged       = "input_changed"
	claudeIncomplete   = "lifecycle_incomplete"
	claudeLeafOpen     = "journal_leaf_unsettled"
	// claudeUnclear: Claude Code's status record doesn't say whether it runs
	// a turn, as while a dialog is open.
	claudeUnclear      = "status_unclear"
	claudeUnidentified = "identity_unavailable"
	claudePromptSubmit = "UserPromptSubmit"
	claudePreTool      = "PreToolUse"
	claudePostTool     = "PostToolUse"
	// claudePostToolFailure ends a tool call that failed: a command that
	// exited non-zero or an MCP tool that reported an error.
	claudePostToolFailure = "PostToolUseFailure"
	claudeStop            = "Stop"
	claudeStopFailure     = "StopFailure"
	claudeBash            = harness.ClaudeBash
	claudeHooksKey        = "hooks"

	claudeSettings = "/tmp/sproozi-native/claude-settings.json"
	// claudeHookCommand is what each lifecycle hook runs.
	claudeHookCommand = "/usr/local/bin/native-session observe-claude"
)

const opClaudeHook harness.NativeOp = "observe-claude"

// Native hooks and their journal are workload-accessible completion hints. They
// authorize only controlled process shutdown, never accounting or writer fences.
type claudeHook struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Event          string `json:"hook_event_name"`
	ToolID         string `json:"tool_use_id"`
	ToolName       string `json:"tool_name"`
	StopActive     *bool  `json:"stop_hook_active"`
	// AgentID names the subagent a hook comes from; the main agent's have none.
	AgentID string `json:"agent_id"`
	// Interrupt is PostToolUseFailure's report that the user interrupted
	// the call rather than the call failing.
	Interrupt *bool `json:"is_interrupt"`
	// Prompt is UserPromptSubmit's submitted text. A task launch compares it
	// with its task and keeps only the result.
	Prompt string `json:"prompt"`
}

// claudeTurn is where the current Claude turn stands. accept is its only
// transition function.
type claudeTurn int

const (
	// turnIdle: no prompt was submitted in this visit.
	turnIdle claudeTurn = iota
	// turnRunning: a prompt was submitted and the turn has not ended; only
	// a running turn starts tools.
	turnRunning
	// turnCompleted: the turn ended with a safe Stop.
	turnCompleted
	// turnFailed: the turn ended on an API error (StopFailure) with no prompt
	// queued behind it. Only a new prompt starts another turn.
	turnFailed
)

type claudeLifecycle struct {
	// id is the conversation the last hook named. /clear, /resume and /branch
	// each change it.
	id   string
	turn claudeTurn
	// everCompleted records that some turn of this visit completed, and kept
	// the conversation of the last one that did.
	everCompleted bool
	kept          string
	// queued records a prompt submitted while a turn ran. It may start the
	// next turn, so a failure of the running one is not the last.
	queued bool
	// lastHook is when the last lifecycle hook arrived, and lastPrompt when
	// the last one that reported a prompt did, accepted or not.
	lastHook, lastPrompt time.Time
	input                uint64
	// pending maps each running tool's ID to its name.
	pending   map[string]string
	lastEvent string
	rejected  string
	// taskTurn records that the current turn's prompt was the launch's task,
	// the counterpart of Codex's task text in its new completed turn.
	taskTurn bool
}

// taskPromptUnobserved: a task launch's completed turn did not follow its
// task's prompt.
const taskPromptUnobserved = "task_prompt_unobserved"

// Completion diagnostics describe the observer's state without disclosing
// prompts, tool arguments, native journal bytes or selected filesystem paths.
type claudeCompletion = harness.NativeCompletion

func (s *server) claudeCompletion() *claudeCompletion {
	s.mu.Lock()
	c := s.claude
	d := &claudeCompletion{Started: c.turn != turnIdle, Completed: c.turn == turnCompleted, PendingTools: len(c.pending),
		PromptGeneration: c.input, InputGeneration: s.inputGeneration,
		LastEvent: c.lastEvent, Rejected: c.rejected}
	s.mu.Unlock()
	_, _, err := s.observeClaudeTurn()
	d.Observation = claudeObservation(err)
	return d
}

// claudeUnfinished is why observeClaudeTurn found no ended turn, as one of the
// completion diagnostics' observations.
type claudeUnfinished string

func (e claudeUnfinished) Error() string { return "claude turn has not ended: " + string(e) }

// claudeObservation is observeClaudeTurn's result for the diagnostics.
// Unknown errors, such as an OS path, must not cross that boundary as native
// payloads.
func claudeObservation(err error) string {
	var unfinished claudeUnfinished
	switch {
	case err == nil:
		return "settled"
	case errors.As(err, &unfinished):
		return string(unfinished)
	case errors.Is(err, harness.ErrClaudeUnsettled), errors.Is(err, harness.ErrClaudeNoMessage),
		errors.Is(err, errClaudeUnanswered):
		return claudeLeafOpen
	}
	return journalUnavailable
}

// claudeWaiting is what a graceful stop of Claude Code waits for, from its
// completion observation.
func (s *server) claudeWaiting() string {
	switch s.claudeCompletion().Observation {
	case pendingTools:
		return "a running Claude Code tool to finish"
	case inputChanged:
		return "terminal input sent after the last Claude Code turn to settle"
	case claudeUnidentified:
		return "Claude Code to report its conversation"
	case claudeIncomplete:
		return "the current Claude Code turn to finish"
	case claudeUnclear:
		if record, found, err := s.claudeStatus(); err == nil && found && record.Status == claudeStatusWaiting {
			return "Claude Code, whose open dialog hides whether a command still runs"
		}
		return "Claude Code's own status record, which does not show whether a turn is running"
	case "settled":
		return "Claude Code to stop"
	}
	return "Claude Code's transcript to settle"
}

// claudeDialog is the open dialog a stop would wait for. Claude Code's record
// then doesn't say whether anything runs behind it, so a stop can end only if
// nothing was typed since the last prompt and the hooks show nothing running.
func (s *server) claudeDialog() string {
	v := s.claudeView()
	running := v.lifecycle.turn == turnRunning || len(v.lifecycle.pending) != 0
	if v.record.Status != claudeStatusWaiting || !v.typed && !running {
		return ""
	}
	return "an open Claude Code dialog, such as the one /model opens, to be closed"
}

func (s *server) claudeHook(h *claudeHook) response {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := response{Op: opClaudeHook, State: s.life.phase.wire()}
	if h == nil || !nativeAdapters[s.config.Harness].observesHooks || !s.life.phase.running() {
		r.Error = "Claude lifecycle observer is unavailable"
		s.claude.rejected = "observer_unavailable"
		return r
	}
	relative, err := harness.ClaudeProjectPath(workspace, h.SessionID)
	// The transcript's path says whose hook it is. The directory a hook reports
	// doesn't: a command's cd moves it.
	if err != nil || h.TranscriptPath != filepath.Join(claudeHome, relative) {
		r.Error = "Claude lifecycle identity conflicts with selected native state"
		s.claude.rejected = "identity_conflict"
		return r
	}
	if h.AgentID != "" {
		// A subagent runs in the foreground, within the Agent or Skill call or
		// the turn that started it, whose own hooks already hold the turn. So
		// none of a subagent's says anything more:
		//
		//   - PreToolUse, PostToolUse and PostToolUseFailure are its own calls.
		//   - StopFailure ends the subagent on an API error. The main agent is
		//     told by its Agent call and goes on. This can arrive after that
		//     call ended.
		//   - UserPromptSubmit and Stop are the main agent's. A subagent
		//     reports SubagentStart and SubagentStop, which aren't observed.
		//   - Its conversation may be one the person has left since.
		return r
	}
	if h.SessionID != s.claude.id {
		// The person moved to another conversation, as with /clear, so no turn
		// or tool of the one before still runs.
		s.claude.turn, s.claude.queued, s.claude.pending, s.claude.taskTurn = turnIdle, false, nil, false
	}
	s.claude.id = h.SessionID
	s.claude.lastHook = time.Now()
	if h.Event == claudePromptSubmit {
		s.claude.lastPrompt = s.claude.lastHook
	}
	if err = s.claude.accept(*h, s.inputGeneration); err != nil {
		r.Error = err.Error()
		s.claude.rejected = "invalid_lifecycle_transition"
	} else {
		s.claude.lastEvent, s.claude.rejected = h.Event, ""
		if h.Event == claudeStop {
			s.claude.kept = h.SessionID
		}
		if h.Event == claudePromptSubmit {
			// Only the task's own turn can complete a task launch.
			s.claude.taskTurn = s.config.Task != "" && h.Prompt == s.config.Task
		}
	}
	return r
}
func (c *claudeLifecycle) accept(h claudeHook, input uint64) error {
	switch h.Event {
	case claudePromptSubmit:
		if len(c.pending) != 0 {
			return errors.New("claude prompt arrived with pending tools")
		}
		c.queued = c.turn == turnRunning
		c.turn, c.input = turnRunning, input
		c.pending = map[string]string{}
	case claudePreTool:
		if c.turn != turnRunning || !validClaudeTool(h) || c.pending[h.ToolID] != "" {
			return errors.New("unsupported Claude tool start")
		}
		c.pending[h.ToolID] = h.ToolName
	case claudePostTool:
		if !validClaudeTool(h) || c.pending[h.ToolID] != h.ToolName {
			return errors.New("unmatched Claude tool completion")
		}
		delete(c.pending, h.ToolID)
	case claudePostToolFailure:
		// An interrupted call is outside the supported lifecycle and stays
		// pending.
		if !validClaudeTool(h) || c.pending[h.ToolID] != h.ToolName || h.Interrupt == nil || *h.Interrupt {
			return errors.New("unmatched or interrupted Claude tool failure")
		}
		delete(c.pending, h.ToolID)
	case claudeStop:
		// The model also answers a "!" command's output. That reports no
		// prompt, so its Stop is refused here and the client's status record
		// shows its end.
		if c.turn != turnRunning || len(c.pending) != 0 || h.StopActive == nil || *h.StopActive {
			return errors.New("claude turn has no safe Stop observation")
		}
		c.turn, c.everCompleted, c.queued = turnCompleted, true, false
	case claudeStopFailure:
		// A repeated failure report of the same turn is accepted.
		if c.turn != turnRunning && c.turn != turnFailed {
			return errors.New("claude turn failure has no started turn")
		}
		// An API error ends the turn; no tool can still be running. A prompt
		// queued during it starts the next one without another report.
		c.pending = map[string]string{}
		if !c.queued {
			c.turn = turnFailed
		}
		c.queued = false
	default:
		return errors.New("unsupported Claude lifecycle event")
	}
	return nil
}
func validClaudeTool(h claudeHook) bool {
	return harness.ClaudeSupportedTool(h.ToolName) && h.ToolID != "" && len(h.ToolID) <= 256 &&
		!strings.ContainsAny(h.ToolID, "\x00\r\n")
}

// claudeTurnless reports that a gated first visit has no Claude conversation
// to keep: no prompt was ever submitted, or every submitted turn ended on an
// API error before any turn completed. A failed transcript is not a
// resumable checkpoint, so it is left behind.
func (s *server) claudeTurnless() bool {
	record, found, err := s.claudeStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.claude
	busy := found && record.Status == claudeStatusBusy
	unclear := err != nil || found && record.Status != claudeStatusIdle
	if busy || unclear && s.lastInputAt.After(c.lastPrompt) {
		// Something runs, or may run, that reported no prompt, such as a "!"
		// command.
		return false
	}
	if c.turn == turnIdle {
		return c.id == ""
	}
	return c.turn == turnFailed && !c.everCompleted && len(c.pending) == 0
}

// claudeTurnReady reports a completed turn with no running tool and no
// unsettled input after it. Input after the completed turn blocks the stop
// until it settles: a submitted or queued prompt reports UserPromptSubmit and
// clears the completion, while terminal replies, focus reports and drafts do
// not. A task launch's completed turn must be the one its task's prompt
// started. The caller holds s.mu.
func (s *server) claudeTurnReady() bool {
	c := s.claude
	return c.turn == turnCompleted && len(c.pending) == 0 && (c.input == s.inputGeneration || s.inputSettled()) &&
		(s.config.Task == "" || c.taskTurn)
}

// claudeRestoredUnchanged reports a resumed visit in which no prompt was
// submitted: its selected conversation is the restored one, so a stop needs no
// new turn. Unsubmitted input must have settled. A task launch always needs
// its task's new turn. The caller holds s.mu.
func (s *server) claudeRestoredUnchanged() bool {
	c := s.claude
	return c.turn == turnIdle && s.config.ThreadID != "" && s.config.Task == "" && len(c.pending) == 0 &&
		(s.inputGeneration == 0 || s.inputSettled())
}

// claudeStatusRecord is Claude Code's own record of the session its process
// runs, sessions/<pid>.json in its home: "busy" from the start of a turn to
// its end, through tools, automatic retries, prompts queued behind it, "!"
// commands and compaction; "waiting" while a dialog is open, whatever runs
// behind it; and "idle" otherwise.
type claudeStatusRecord struct {
	// SessionID is the conversation the person is looking at: it follows
	// /clear, /resume and /branch at once.
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
	// UpdatedAt is when Status last changed, in Unix milliseconds.
	UpdatedAt int64 `json:"statusUpdatedAt"`
	// Bridge names the vendor's session while remote control is connected.
	Bridge string `json:"bridgeSessionId"`
}

const (
	claudeStatusIdle    = "idle"
	claudeStatusBusy    = "busy"
	claudeStatusWaiting = "waiting"
)

// claudeStatusMaxBytes bounds a status record, which is below 1 KiB.
const claudeStatusMaxBytes = 64 << 10

// claudeStatusOf returns the status record of process pid.
func claudeStatusOf(home string, pid int) (claudeStatusRecord, error) {
	var record claudeStatusRecord
	data, _, err := readNativeFile(home, fmt.Sprintf("sessions/%d.json", pid), claudeStatusMaxBytes)
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(data, &record); err != nil {
		return record, errors.New("claude status record is incomplete")
	}
	return record, nil
}

// claudeStatus returns the status record of the supervised Claude Code. A
// claude the agent itself runs with a tool writes a record of its own, under
// its own process ID. found is false when there is none, and err reports one
// that cannot be read, such as a record being written.
func (s *server) claudeStatus() (record claudeStatusRecord, found bool, err error) {
	s.mu.Lock()
	native := s.native
	s.mu.Unlock()
	if native == nil {
		return claudeStatusRecord{}, false, nil
	}
	record, err = claudeStatusOf(claudeHome, native.PID())
	if errors.Is(err, os.ErrNotExist) {
		return claudeStatusRecord{}, false, nil
	}
	if err != nil {
		return claudeStatusRecord{}, false, err
	}
	if _, err = harness.ClaudeProjectPath(workspace, record.SessionID); err != nil {
		return claudeStatusRecord{}, false, err
	}
	return record, true, nil
}

// errClaudeUnanswered reports a turn the lifecycle saw complete whose answer
// has not reached the transcript.
var errClaudeUnanswered = errors.New("claude transcript has no settled final answer")

// observeClaudeTurn reports the conversation a stop keeps and its last turn,
// once nothing runs: no turn, tool, retry, queued prompt, "!" command or
// compaction. It relies, in this order, on
//
//   - Claude Code's own status record: idle since after the last prompt, for
//     turnlessSettle, with terminal input settled. The status changes up to
//     about 0.1 s before a turn's last rows reach the transcript. This is the
//     only evidence of a turn the user interrupted, which reports no hook.
//   - The lifecycle hooks: the turn reported its Stop, or the visit resumed a
//     conversation and no prompt followed. A record that says busy, or
//     doesn't say, overrules them.
//   - When the record doesn't say, because a dialog is open, it can't be read
//     or it holds a word this version doesn't know: nothing was typed since
//     the last prompt, the hooks show no turn or tool, and the transcript
//     records that its last turn ended, with no prompt queued, and has been
//     still for turnlessSettle. A "!" command or a compaction takes typing to
//     start, and shows in neither the hooks nor the transcript while it runs.
//
// A task's stop is its completion, so only its own turn's Stop counts.
func (s *server) observeClaudeTurn() (string, string, error) {
	v := s.claudeView()
	if id, turn, written, ended, err := v.recordedEnd(); ended {
		if err != nil && s.endsUnsaved(err, written) {
			return id, "", nil
		}
		return id, turn, err
	}
	if category := v.unfinished(); category != "" {
		return "", "", claudeUnfinished(category)
	}
	current := v.conversations.current
	turn, written, err := v.conversations.read(current)
	if err != nil && s.endsUnsaved(err, written) {
		return current, "", nil
	}
	if err == nil && !turn.Completed && !v.restored {
		err = errClaudeUnanswered
	}
	return current, turn.Row, err
}

// claudeView is what the supervisor knows of Claude Code at one moment.
type claudeView struct {
	record claudeStatusRecord
	// idle and busy are what the status record says; unclear: there is one,
	// and it says neither.
	idle, busy, unclear bool
	lifecycle           claudeLifecycle
	conversations       claudeConversations
	// same: the hooks speak for the open conversation.
	same bool
	// settled: no terminal input is on its way; typed: some came since the
	// last prompt; moved: some came since the turn the hooks saw complete.
	settled, typed, moved bool
	// ready: the hooks saw the turn complete; restored: nothing ran since the
	// conversation was restored.
	ready, restored bool
	task            bool
}

func (s *server) claudeView() claudeView {
	record, found, err := s.claudeStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.claude
	hooked := cmp.Or(c.id, s.config.ThreadID)
	v := claudeView{record: record, lifecycle: c, task: s.config.Task != "",
		idle: found && record.Status == claudeStatusIdle, busy: found && record.Status == claudeStatusBusy,
		conversations: claudeConversations{current: hooked, kept: cmp.Or(c.kept, s.config.ThreadID), last: c.id,
			launched: s.launched, maxBytes: s.config.RolloutMaxBytes},
		settled: s.inputSettled(), typed: s.lastInputAt.After(c.lastPrompt), moved: s.inputGeneration != c.input,
		ready: s.claudeTurnReady(), restored: s.claudeRestoredUnchanged()}
	v.unclear = err != nil || found && !v.idle && !v.busy
	if found {
		v.conversations.current = record.SessionID
	}
	v.same = v.conversations.current == hooked
	return v
}

// recordedEnd is the conversation and turn to keep, once Claude Code's own
// records show that the turn ended, and when the conversation was last written.
func (v claudeView) recordedEnd() (id, row string, written time.Time, ended bool, err error) {
	if v.task || !v.settled || v.busy || v.conversations.current == "" {
		return "", "", written, false, nil
	}
	if since := time.UnixMilli(v.record.UpdatedAt); v.idle {
		if !since.After(v.lifecycle.lastPrompt) || time.Since(since) < turnlessSettle {
			return "", "", written, false, nil
		}
		id, turn, written, err := v.conversations.turn()
		return id, turn.Row, written, true, err
	}
	if v.lifecycle.turn == turnRunning || len(v.lifecycle.pending) != 0 || v.unclear && v.typed {
		return "", "", written, false, nil
	}
	id, turn, written, err := v.conversations.turn()
	return id, turn.Row, written, err == nil && turn.Recorded && time.Since(written) >= turnlessSettle, nil
}

// unfinished is the category of the work that may still run, empty when the
// hooks saw the open conversation's turn complete.
func (v claudeView) unfinished() string {
	c := v.lifecycle
	switch {
	case len(c.pending) != 0:
		return pendingTools
	case !v.restored && v.moved && !v.settled:
		return inputChanged
	case v.busy:
		return claudeIncomplete
	case v.conversations.current == "":
		return claudeUnidentified
	case c.turn == turnCompleted && v.task && !c.taskTurn:
		return taskPromptUnobserved
	case v.unclear && c.turn != turnRunning && (v.typed || !v.restored && !v.task):
		return claudeUnclear
	case !v.ready && !v.restored || !v.same:
		return claudeIncomplete
	}
	return ""
}

// claudeConversations chooses the conversation a stop keeps and a resume
// opens: the one the person is looking at. One with no reply yet, as straight
// after /clear, has nothing to keep, so the last one that had a completed
// turn is kept instead.
type claudeConversations struct {
	// current is the open conversation, kept the last one with a completed
	// turn, and last the last one that reported a hook.
	current, kept, last string
	launched            launch
	maxBytes            int64
}

// turn is the last turn of the conversation to keep, and when its transcript
// was last written.
func (c claudeConversations) turn() (id string, turn harness.ClaudeTurn, written time.Time, err error) {
	err = harness.ErrClaudeNoMessage
	for _, next := range []string{c.current, c.kept, c.last} {
		if next == "" || next == id {
			continue
		}
		read, at, readErr := c.read(next)
		if errors.Is(readErr, harness.ErrClaudeNoMessage) || errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil || read.Replied {
			return next, read, at, readErr
		}
		if id == "" {
			id, turn, written, err = next, read, at, nil
		}
	}
	return id, turn, written, err
}

// claudeOpen is the open conversation, or the one before it when that has no
// message yet.
func (s *server) claudeOpen() (thread string, known bool) {
	c := s.claudeView().conversations
	for _, id := range []string{c.current, c.kept, c.last} {
		if id == "" {
			continue
		}
		if _, _, err := c.read(id); !errors.Is(err, harness.ErrClaudeNoMessage) && !errors.Is(err, os.ErrNotExist) {
			return id, true
		}
	}
	// None is certain only when no transcript says otherwise: the hooks name
	// the conversations, and may have failed.
	project, err := harness.ClaudeProjectPath(workspace, uuid.Nil.String())
	if err != nil {
		return "", false
	}
	entries, err := os.ReadDir(filepath.Dir(filepath.Join(claudeHome, project)))
	if err != nil {
		return "", errors.Is(err, os.ErrNotExist)
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if _, err = harness.ClaudeProjectPath(workspace, id); !ok || err != nil {
			continue
		}
		if _, _, err = c.read(id); !errors.Is(err, harness.ErrClaudeNoMessage) && !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
	}
	return "", true
}

func (c claudeConversations) read(id string) (harness.ClaudeTurn, time.Time, error) {
	path, err := harness.ClaudeProjectPath(workspace, id)
	if err != nil {
		return harness.ClaudeTurn{}, time.Time{}, err
	}
	data, written, err := readNativeFile(claudeHome, path, c.maxBytes)
	if err != nil {
		return harness.ClaudeTurn{}, written, err
	}
	state := harness.ClaudeState{ThreadID: id, Workspace: workspace, Path: path, Transcript: data}
	state.InterruptedTurn = c.launched.interrupted(path, data, func(rows []byte) string {
		before := state
		before.Transcript = rows
		return before.Unended(c.maxBytes)
	})
	turn, err := harness.ReadClaudeTurn(state, c.maxBytes)
	return turn, written, err
}

// readNativeFile reads a bounded regular file of a harness's home, and when it
// was last written. It follows no link and never blocks: the agent can write
// there. The time is read after the content, so a later row is never missed
// as quiet.
func readNativeFile(home, relative string, maxBytes int64) ([]byte, time.Time, error) {
	directory := home
	for step := range strings.SplitSeq(filepath.Dir(relative), "/") {
		info, err := os.Lstat(directory)
		if err != nil {
			return nil, time.Time{}, err
		}
		if !info.IsDir() {
			return nil, time.Time{}, errors.New("unsafe native directory")
		}
		directory = filepath.Join(directory, step)
	}
	if info, err := os.Lstat(directory); err != nil || !info.IsDir() {
		return nil, time.Time{}, cmp.Or(err, errors.New("unsafe native directory"))
	}
	name := filepath.Join(home, relative)
	f, err := harness.OpenOwn(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK)
	if errors.Is(err, fs.ErrPermission) {
		// Not even its owner can read it: it can't be saved, and when it was
		// last written says whether a stop may go on without it.
		var written time.Time
		if info, statErr := os.Lstat(name); statErr == nil {
			written = info.ModTime()
		}
		return nil, written, fmt.Errorf("%w: %w", harness.ErrStateRefused, err)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, time.Time{}, cmp.Or(err, errors.New("unsafe native file"))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, time.Time{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if int64(len(data)) > maxBytes {
		return nil, info.ModTime(), fmt.Errorf("%w: %w", harness.ErrStateRefused, harness.ErrStateTooLarge)
	}
	return data, info.ModTime(), nil
}

// claudePreferences approves the gateway placeholder key when there is one.
// With none, Claude Code uses its own sign-in from the mounted
// .credentials.json, which /login creates (ADR 0047). Claude Code 2.1.318 and
// later ignore and drop bypassPermissionsModeAccepted; the settings file's
// skipDangerousModePermissionPrompt answers their confirmation instead. It
// stays for the older clients the movement proofs recorded.
func claudePreferences(env []string) map[string]any {
	preferences := map[string]any{"theme": "dark", "hasCompletedOnboarding": true,
		"bypassPermissionsModeAccepted": true,
		// A CLAUDE.md that imports a file from outside the workspace would
		// otherwise open a dialog before the first prompt. Declined, the
		// import is left out.
		"projects": map[string]any{workspace: map[string]any{"hasTrustDialogAccepted": true,
			"hasClaudeMdExternalIncludesApproved": false, "hasClaudeMdExternalIncludesWarningShown": true}}}
	// The registry names the variable that carries the placeholder key.
	claude, _ := harness.Managed(harness.NativeClaude)
	for _, entry := range env {
		if key, ok := strings.CutPrefix(entry, claude.KeyEnv+"="); ok && key != "" {
			tail := key[max(0, len(key)-20):]
			preferences["customApiKeyResponses"] = map[string]any{"approved": []string{tail}, "rejected": []string{}}
		}
	}
	return preferences
}

func prepareClaudeLaunch(c config, _ string, env []string) ([]string, []string, error) {
	env = append(env, "CLAUDE_CONFIG_DIR="+claudeHome)
	preferences := claudePreferences(env)
	if c.RemoteName != "" {
		// Switching remote control on is the consent its one-time dialog asks for.
		preferences["remoteDialogSeen"] = true
	}
	if err := installClaudeJSON(filepath.Join(claudeHome, ".claude.json"), preferences); err != nil {
		return nil, nil, err
	}
	if err := installClaudeJSON(claudeSettings, harness.ClaudeManagedSettings(claudeHookCommand)); err != nil {
		return nil, nil, err
	}
	if err := installManagedClaudePlugin(claudePlugin); err != nil {
		return nil, nil, err
	}
	profile, err := loadProfile(c)
	if err != nil {
		return nil, nil, fmt.Errorf("profile: %w", err)
	}
	withSkills, err := installProfilePlugin(profilePlugin, profile)
	if err != nil {
		return nil, nil, err
	}
	return claudeArguments(c, profile, withSkills), append(env, claudeEnvironment(c)...), nil
}

// claudeEnvironment is what a launch sets beside the sign-in and the home.
// Without background tasks the Agent tool starts a subagent only in the
// foreground, whatever the model asks for. Agent view would move the session to
// a process of its own with /background, where no stop could save it.
func claudeEnvironment(c config) []string {
	env := []string{"DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=1",
		"CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION=false", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1",
		"CLAUDE_CODE_DISABLE_AGENT_VIEW=1"}
	// The one switch also refuses remote control and /usage, so a person's own
	// sign-in sets the parts of it that Sproozi needs. Neither exists with a
	// key that the gateway holds, and nobody types in a task.
	if c.SignInDirectory == "" || c.Task != "" {
		return append(env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	}
	return append(env, "DISABLE_TELEMETRY=1", "DISABLE_ERROR_REPORTING=1",
		"CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1")
}

// claudeArguments keeps every setting source disabled. Sproozi instructions
// follow the approved instructions, and the profile's follow those; skills and
// the control connection come only from the supervisor's plugins and MCP
// configuration. Naming the workspace as an additional directory makes Claude
// Code read its CLAUDE.md (claudeEnvironment), and none of its settings, hooks,
// skills, agents or MCP servers.
func claudeArguments(c config, profile agentprofile.Profile, withSkills bool) []string {
	tools := strings.Join(harness.ClaudeTools, ",")
	args := []string{"--tools", tools, "--allowedTools", tools,
		"--strict-mcp-config", "--mcp-config", c.ClientConfig.ClaudeMCPConfig(), "--plugin-dir", claudePlugin}
	if withSkills {
		args = append(args, "--plugin-dir", profilePlugin)
	}
	args = append(args, "--add-dir", workspace, "--setting-sources", "", "--settings", claudeSettings,
		"--permission-mode", "bypassPermissions",
		"--append-system-prompt", c.Instructions+"\n\n"+profileInstructions(profile, harness.NativeClaude))
	if c.Model != "" && !harness.NativeArgsSelectModel(harness.NativeClaude, c.Args) {
		args = append(args, "--model", c.Model)
	}
	if c.RemoteName != "" && !slices.ContainsFunc(c.Args, func(arg string) bool {
		return arg == "-n" || arg == "--name" || strings.HasPrefix(arg, "--name=")
	}) {
		args = append(args, "--name", c.RemoteName)
	}
	args = append(args, c.Args...)
	if c.ThreadID != "" {
		args = append(args, "--resume", c.ThreadID)
	}
	if c.Task != "" {
		// The task is the one positional prompt, which the interactive client
		// submits at start. "--" keeps a task that starts with a dash literal.
		args = append(args, "--", c.Task)
	}
	return args
}

func installClaudeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// These launch-generated files are never checkpoint-selected. Refuse an
	// existing settings/preference path supplied by a restored workspace/state.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(err) {
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return errors.New("unsafe Claude launch settings")
		}
		existing, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(existing, data) {
			return errors.New("claude launch settings conflict")
		}
		return nil
	}
	if err != nil {
		return errors.New("fresh Claude launch settings are unavailable")
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// claudeHookMaxBytes bounds one hook payload. PostToolUse carries the tool's
// whole result: an edited file as it was before, or a PDF or picture that was
// read. A payload past the bound fails the hook, which leaves the call pending.
// A task then doesn't complete; a session's stop still goes by Claude Code's
// status record.
const claudeHookMaxBytes = 64 << 20

// readClaudeHook returns as soon as one whole JSON object has arrived, not
// at the end of the input: the hook's report must not depend on when Claude
// Code closes the hook's stdin. Input that never completes an object holds
// the hook until Claude Code's hook timeout kills it; without an object there
// is nothing to report sooner. Bytes already read after the object, other
// than whitespace, refuse the payload. The bound counts every byte read: the
// object and whatever was read with it.
func readClaudeHook(input io.Reader) (*claudeHook, error) {
	counted := &countingReader{r: io.LimitReader(input, claudeHookMaxBytes+1)}
	decoder := json.NewDecoder(counted)
	var raw json.RawMessage
	err := decoder.Decode(&raw)
	if counted.n > claudeHookMaxBytes {
		return nil, errors.New("claude hook payload exceeds limit")
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, errors.New("claude hook payload is incomplete")
	}
	if err != nil {
		return nil, err
	}
	trailing, _ := io.ReadAll(decoder.Buffered())
	if len(bytes.TrimSpace(trailing)) != 0 {
		return nil, errors.New("claude hook payload has trailing data")
	}
	var h claudeHook
	// Pinned hook payloads also contain tool-input and tool-output fields.
	// They are opaque; only the selected lifecycle identity, the tool's name
	// and ID, and a submitted prompt (compared with a task) are consumed here.
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
