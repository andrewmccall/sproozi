package harness

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	posixpath "path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	claudeUser      = "user"
	claudeAssistant = "assistant"
	claudeSystem    = "system"
	claudeText      = "text"
)

var claudeSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var claudeProjectCharacters = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeMCPTool is Claude Code's name for a tool of a configured MCP server:
// mcp__<server>__<tool>. Sproozi server names have no underscore, so the
// server part ends at the first double underscore.
var claudeMCPTool = regexp.MustCompile(`^mcp__[A-Za-z0-9-]{1,63}__[A-Za-z0-9_-]{1,128}$`)

// ClaudeBash is Claude Code's foreground shell tool.
const ClaudeBash = "Bash"

const claudeEdit = "Edit"

// ClaudeTools are the built-in tools of a managed Claude Code session: the
// ones that work in the workspace and end within the turn that called them.
// Claude Code offers Glob and Grep only to a launch that names them.
var ClaudeTools = []string{ClaudeBash, ClaudeSkill, "Read", claudeEdit, "Write", "NotebookEdit", "Glob", "Grep", "Agent"}

// ClaudeSupportedTool reports a tool a managed session offers Claude Code,
// whose calls its lifecycle hooks pair: one of ClaudeTools, also when a
// subagent calls it, or a tool of a configured MCP server such as the sproozi
// control connection's mcp__sproozi__diagnose. The transcript's rules don't depend on it.
func ClaudeSupportedTool(name string) bool {
	return slices.Contains(ClaudeTools, name) || claudeMCPTool.MatchString(name)
}

// ClaudeSkill is Claude Code's tool for loading a skill. Managed sessions load
// skills only from the supervisor's plugins: the sproozi plugin's
// sproozi-access and the profile plugin's skills.
const ClaudeSkill = "Skill"

// ClaudeState selects one primary conversation transcript, excluding credential
// and settings files, indexes, shell snapshots and subagent state. Historical
// permissionMode fields remain opaque; fresh trusted launch options must select
// destination permissions independently, with native override behavior verified.
// Workspace selects the native project directory; historical cwd fields remain
// opaque and are not rewritten when the destination workspace changes.
// Native context and prompt snapshots remain history, not proof of approved
// instructions or completion. Both require independent trusted observations.
type ClaudeState struct {
	ThreadID   string
	Workspace  string
	Path       string
	Transcript []byte
	// InterruptedTurn is the last message row when a deadline stopped its
	// turn before it ended (UnendedTurn).
	InterruptedTurn string `json:",omitempty"`
}

// ClaudeProjectPath returns the exact project path exercised by the native
// client. Lookup never scans another project or adopts a different native ID.
func ClaudeProjectPath(workspace, threadID string) (string, error) {
	if !claudeSessionID.MatchString(threadID) || (!posixpath.IsAbs(workspace) && !filepath.IsAbs(workspace)) ||
		(posixpath.Clean(workspace) != workspace && filepath.Clean(workspace) != workspace) || strings.ContainsRune(workspace, 0) {
		return "", errors.New("invalid Claude checkpoint selection")
	}
	project := claudeProjectCharacters.ReplaceAllString(workspace, "-")
	return "projects/" + project + "/" + threadID + ".jsonl", nil
}

// CaptureClaudeState selects exact bounded transcript bytes after the caller
// has independently stopped every native/workspace writer. It verifies what
// ReadClaudeTurn does, not how the last turn ended.
// A final row the stopped writer did not finish is left out (stoppedJournal).
func CaptureClaudeState(home, workspace, threadID string, maxBytes int64) (ClaudeState, error) {
	return captureClaudeState(home, workspace, threadID, "", maxBytes)
}

func captureClaudeState(home, workspace, threadID string, unended UnendedTurn, maxBytes int64) (ClaudeState, error) {
	path, err := ClaudeProjectPath(workspace, threadID)
	if err != nil || maxBytes <= 0 {
		return ClaudeState{}, errors.New("invalid Claude checkpoint selection")
	}
	if err = stateDirectories(home, filepath.Dir(path), false, claudeUnsafeDirectory); err != nil {
		return ClaudeState{}, err
	}
	name := filepath.Join(home, filepath.FromSlash(path))
	info, err := os.Lstat(name)
	if err != nil {
		return ClaudeState{}, stateFileError(err)
	}
	if !info.Mode().IsRegular() {
		return ClaudeState{}, refusedState(errors.New("unsafe Claude transcript"))
	}
	if info.Size() > maxBytes {
		return ClaudeState{}, refusedState(ErrStateTooLarge)
	}
	file, err := os.Open(name)
	if err != nil {
		return ClaudeState{}, stateFileError(err)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxBytes+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return ClaudeState{}, stateFileError(errors.Join(readErr, closeErr))
	}
	state := ClaudeState{ThreadID: threadID, Workspace: workspace, Path: path, Transcript: stoppedJournal(data)}
	// Claude Code doesn't record every end, so a turn that only looks
	// unfinished is marked when a deadline stopped it but never refused.
	if rows, err := scanClaudeRows(state, maxBytes); err == nil && rows.unfinished() && unended.accepts(rows.last) {
		state.InterruptedTurn = rows.last
	}
	if _, _, err = EndedClaudeTurn(state, maxBytes); err != nil {
		return ClaudeState{}, refusedState(err)
	}
	return state, nil
}

// captureClaude is Claude Code's Harness.CaptureState: its transcript's path
// encodes the workspace.
func captureClaude(home, workspace, threadID string, unended UnendedTurn, maxBytes int64) (ConversationState, error) {
	return capturedState(captureClaudeState(home, workspace, threadID, unended, maxBytes))
}

// Interrupted is the last message row of a turn a deadline stopped before it
// ended.
func (s ClaudeState) Interrupted() string { return s.InterruptedTurn }

// Kind is NativeClaude.
func (s ClaudeState) Kind() NativeKind { return NativeClaude }

// Thread is the harness conversation ID (`threadId`).
func (s ClaudeState) Thread() string { return s.ThreadID }

// Size is the transcript's length.
func (s ClaudeState) Size() int { return len(s.Transcript) }

// FinalTurn is EndedClaudeTurn's row, whether or not its turn completed:
// Claude Code resumes both. Claude Code writes no row for every end, so only
// the supervisor's acknowledged stop shows that the turn ended.
func (s ClaudeState) FinalTurn(maxBytes int64) (string, error) {
	row, _, err := EndedClaudeTurn(s, maxBytes)
	return row, err
}

// Restore is RestoreClaudeState, at the destination workspace's project
// path.
func (s ClaudeState) Restore(home, workspace string, maxBytes int64) error {
	return RestoreClaudeState(home, workspace, s, maxBytes)
}

// FinalText is ClaudeFinalText.
func (s ClaudeState) FinalText(maxBytes int64) (string, error) { return ClaudeFinalText(s, maxBytes) }

// ValidateContinuity finds no evidence to compare: Claude Code's transcript
// is no proof of approved instructions, so the trusted launch supplies them
// fresh and holds them invariant (ADR 0011). checkpoint.ValidateContinuity
// checks the digest's form.
func (s ClaudeState) ValidateContinuity(string, int64) error { return nil }

// RestoreClaudeState publishes the same transcript bytes at the destination's
// exact native project path. Configuration and approved instructions are supplied
// independently by the destination. Existing transcripts are never overwritten.
func RestoreClaudeState(home, workspace string, state ClaudeState, maxBytes int64) error {
	if _, _, err := EndedClaudeTurn(state, maxBytes); err != nil {
		return err
	}
	path, err := ClaudeProjectPath(workspace, state.ThreadID)
	if err != nil {
		return err
	}
	if err = stateDirectories(home, filepath.Dir(path), true, claudeUnsafeDirectory); err != nil {
		return err
	}
	return writeStateFile(filepath.Join(home, filepath.FromSlash(path)), state.Transcript)
}

// claudeUnsafeDirectory refuses a link or non-directory on the transcript's
// path.
const claudeUnsafeDirectory = "unsafe Claude native directory"

type claudeBlock struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Text      string `json:"text"`
	ToolUseID string `json:"tool_use_id"`
}

// claudeNoContent is the text Claude Code records for a reply with no content.
const claudeNoContent = "(no content)"

// ClaudeFinalText returns the reply that ends at the selected transcript leaf,
// or at the last completed turn's when the final turn did not complete (empty
// when none did): the text blocks of that final API message, in order, joined by newlines.
// Claude Code writes each content block of one reply as its own row with the
// same message ID. A reply Claude recorded as having no content is empty. The
// text is untrusted workload output, never completion or accounting evidence.
func ClaudeFinalText(state ClaudeState, maxBytes int64) (string, error) {
	rows, err := readClaudeRows(state, maxBytes)
	if err != nil {
		return "", err
	}
	leaf := cmp.Or(rows.leaf, rows.answer)
	if leaf == "" {
		return "", nil
	}
	type reply struct {
		message string
		text    []string
	}
	var replies []reply
	for line := range bytes.SplitSeq(state.Transcript, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			UUID    string `json:"uuid"`
			Message struct {
				ID      string          `json:"id"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if len(line) == 0 || json.Unmarshal(line, &row) != nil || (row.Type != claudeUser && row.Type != claudeAssistant) {
			continue
		}
		if row.Type == claudeUser {
			replies = append(replies, reply{})
			continue
		}
		var blocks []claudeBlock
		_ = json.Unmarshal(row.Message.Content, &blocks)
		if n := len(replies); n == 0 || replies[n-1].message != row.Message.ID || row.Message.ID == "" {
			replies = append(replies, reply{message: row.Message.ID})
		}
		last := &replies[len(replies)-1]
		for _, block := range blocks {
			if block.Type == claudeText {
				last.text = append(last.text, block.Text)
			}
		}
		if row.UUID == leaf {
			text := strings.Join(last.text, "\n")
			if text == claudeNoContent {
				text = ""
			}
			return text, nil
		}
	}
	return "", errors.New("claude transcript has no settled final assistant leaf")
}

// ClaudeTurn is what a transcript shows of its conversation's last turn.
//
// None of it is evidence that the turn ended: Claude Code writes no row when
// the user interrupts it before any output or during an automatic retry, so a
// turn still running can look the same. The supervisor decides that from the
// client's own status record.
type ClaudeTurn struct {
	// Row is the UUID of the last message row, or of the settled answer.
	Row string
	// Completed: the last turn's answer is the last message. Any other last
	// message, such as a provider error, an interruption or a prompt with no
	// answer, belongs to a turn that did not complete. Claude Code resumes it
	// with the earlier turns, that prompt and its settled tool calls (ADR
	// 0035).
	Completed bool
	// Replied: the model replied in this conversation at least once.
	Replied bool
	// Recorded: Claude Code wrote a row that ends the last turn, and no
	// prompt is queued behind it.
	Recorded bool
}

// ReadClaudeTurn reads the last turn of a conversation from the rows that
// bear on it: the messages of the main conversation, the tool calls in them,
// the rows that close a turn and the prompt queue. It refuses a transcript
// that is not whole JSON lines within maxBytes at this conversation's own
// path, that holds another conversation's messages, that has no message yet
// (ErrClaudeNoMessage), or whose last reply called a tool with no result
// (ErrClaudeUnsettled). It ignores every other row, whatever its type: an
// ordinary command such as /context or /rename adds rows of its own, and each
// release adds more (ADR 0099).
func ReadClaudeTurn(state ClaudeState, maxBytes int64) (ClaudeTurn, error) {
	rows, err := readClaudeRows(state, maxBytes)
	if err != nil {
		return ClaudeTurn{}, err
	}
	return ClaudeTurn{Row: cmp.Or(rows.leaf, rows.last), Completed: rows.leaf != "", Replied: rows.reply != "",
		Recorded: rows.recorded && rows.queued == 0}, nil
}

// EndedClaudeTurn is ReadClaudeTurn's row and whether its turn completed.
func EndedClaudeTurn(state ClaudeState, maxBytes int64) (row string, completed bool, err error) {
	turn, err := ReadClaudeTurn(state, maxBytes)
	return turn.Row, turn.Completed, err
}

// ErrClaudeNoMessage reports a transcript with no prompt or reply yet, as
// after /clear.
var ErrClaudeNoMessage = errors.New("claude transcript has no message")

// ErrClaudeUnsettled reports a tool call that has no result.
var ErrClaudeUnsettled = errors.New("claude transcript has an unfinished tool call")

// claudeRows follows the rows of a transcript that bear on its last turn.
type claudeRows struct {
	// pending holds the last reply's tool calls that have no result.
	pending map[string]bool
	// reply is the message ID of the model's last reply. Claude Code writes
	// each content block of one reply as its own row.
	reply string
	// last is the last message row, leaf that row when it is an answer, and
	// answer the leaf of the last turn Claude Code recorded as finished.
	last, leaf, answer string
	// recorded: a row closed the last turn; queued counts the prompts waiting
	// behind it.
	recorded bool
	queued   int
}

// unfinished: a tool call has no result, or nothing ended the last turn.
func (c *claudeRows) unfinished() bool { return len(c.pending) != 0 || c.leaf == "" && !c.recorded }

func readClaudeRows(state ClaudeState, maxBytes int64) (*claudeRows, error) {
	rows, err := scanClaudeRows(state, maxBytes)
	switch {
	case err != nil:
		return nil, err
	case len(rows.pending) != 0 && (rows.last == "" || rows.last != state.InterruptedTurn):
		return nil, ErrClaudeUnsettled
	case rows.last == "":
		return nil, ErrClaudeNoMessage
	case rows.last == state.InterruptedTurn:
		// Text before the tool call that was running is no answer.
		rows.leaf = ""
	}
	return rows, nil
}

func scanClaudeRows(state ClaudeState, maxBytes int64) (*claudeRows, error) {
	path, err := ClaudeProjectPath(state.Workspace, state.ThreadID)
	if err != nil || path != state.Path || maxBytes <= 0 || len(state.Transcript) == 0 ||
		int64(len(state.Transcript)) > maxBytes || !bytes.HasSuffix(state.Transcript, []byte{'\n'}) {
		return nil, errors.New("invalid or oversized Claude checkpoint")
	}
	rows := &claudeRows{pending: map[string]bool{}}
	for line := range bytes.SplitSeq(state.Transcript, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		if err = rows.accept(line, state.ThreadID); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// claudeBlocks is a message's content; a plain string is one text block.
func claudeBlocks(row journalRow) []claudeBlock {
	content := row.object("message")["content"]
	var text string
	if json.Unmarshal(content, &text) == nil {
		return []claudeBlock{{Type: claudeText, Text: text}}
	}
	var raw []json.RawMessage
	_ = json.Unmarshal(content, &raw)
	blocks := make([]claudeBlock, len(raw))
	for i := range raw {
		_ = json.Unmarshal(raw[i], &blocks[i])
	}
	return blocks
}

func (c *claudeRows) accept(line []byte, id string) error {
	var row journalRow
	if err := json.Unmarshal(line, &row); err != nil {
		return refusedState(errors.New("malformed Claude transcript"))
	}
	// A subagent's messages are not the conversation's.
	if row.flag("isSidechain") {
		return nil
	}
	kind := row.text("type")
	switch kind {
	case claudeUser, claudeAssistant:
		if row.text("sessionId") != id {
			return refusedState(errors.New("foreign Claude transcript"))
		}
	}
	switch kind {
	case claudeUser:
		c.user(row)
	case claudeAssistant:
		c.assistant(row)
	case claudeSystem:
		switch row.text("subtype") {
		case "stop_hook_summary", "turn_duration":
			// Claude Code closes a finished turn with these.
			if c.leaf != "" && len(c.pending) == 0 {
				c.answer, c.recorded = c.leaf, true
			}
		case "api_error":
			// The request failed and is retried.
			c.leaf, c.recorded = "", false
		}
	case "attachment":
		if row.object("attachment").text("type") == "queued_command" {
			// A prompt queued during the turn joins it.
			c.leaf, c.recorded = "", false
		}
	case "queue-operation":
		c.queue(row.text("operation"))
	}
	return nil
}

// queue follows the prompts typed while a turn runs. Claude Code starts a
// dequeued prompt as the next turn, whose own row follows; removes one that
// joined the running turn; and hands them back for editing with popAll.
func (c *claudeRows) queue(operation string) {
	switch operation {
	case "enqueue":
		c.queued++
	case "dequeue":
		c.leaf, c.recorded, c.queued = "", false, max(0, c.queued-1)
	case "remove":
		c.queued = max(0, c.queued-1)
	case "popAll":
		c.queued = 0
	}
}

// message records a message row that the conversation goes on from, and
// returns its UUID.
func (c *claudeRows) message(row journalRow) (uuid string) {
	c.leaf, c.recorded = "", false
	if uuid = row.text("uuid"); !claudeSessionID.MatchString(uuid) {
		return ""
	}
	c.last = uuid
	return uuid
}

// claudeInterruption begins the row Claude Code writes when the user
// interrupts a turn that had output or a running tool.
const claudeInterruption = "[Request interrupted by user"

func (c *claudeRows) user(row journalRow) {
	blocks := claudeBlocks(row)
	results, interrupted, shell := false, false, false
	for _, block := range blocks {
		switch block.Type {
		case "tool_result":
			results = true
			delete(c.pending, block.ToolUseID)
		case claudeText:
			interrupted = interrupted || strings.HasPrefix(block.Text, claudeInterruption)
			shell = shell || strings.HasPrefix(block.Text, "<bash-")
		}
	}
	// Claude Code's own rows, such as a command's output or a compaction's
	// summary, are no prompt and don't reopen the turn before them. A "!"
	// command is one: the model answers its output.
	own := row.flag("isMeta") || row.flag("isCompactSummary") || row.text("rowSource") == "local" && !shell
	if own && !results {
		return
	}
	c.message(row)
	c.recorded = interrupted
}

func (c *claudeRows) assistant(row journalRow) {
	failed := row.flag("isApiErrorMessage")
	if reply := row.object("message").text("id"); !failed && reply != "" && reply != c.reply {
		// The model is called again only once every call it made has a result.
		c.pending, c.reply = map[string]bool{}, reply
	}
	uuid, answer := c.message(row), false
	for _, block := range claudeBlocks(row) {
		switch {
		case block.Type == "tool_use":
			c.pending[block.ID] = true
		case block.Type == claudeText && block.Text != "":
			answer = true
		}
	}
	// Neither a provider error shown as a reply nor a reply the user cut
	// short is an answer.
	if answer && !failed && !row.flag("isAbortedMidStream") {
		c.leaf = uuid
	}
	c.recorded = failed
}
