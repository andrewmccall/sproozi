package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

var codexThreadID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// codexRolloutPath matches a rollout's path: when it was made, its thread and,
// after the person went back in the conversation, its own ID.
var codexRolloutPath = regexp.MustCompile(`^sessions/[0-9]{4}/[0-9]{2}/[0-9]{2}/rollout-([0-9T-]+)-` +
	codexID + `(?:_` + codexID + `)?\.jsonl$`)

const codexID = `([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`

// codexRolloutNames reads the parts of a rollout's path. A rollout with no ID
// of its own has its thread's.
func codexRolloutNames(name string) (made, thread, id string, ok bool) {
	parts := codexRolloutPath.FindStringSubmatch(name)
	if parts == nil {
		return "", "", "", false
	}
	return parts[1], parts[2], cmp.Or(parts[3], parts[2]), true
}

// CodexState contains conversation data, never authority. Launch configuration,
// authentication, hooks and plugins must be generated independently on restore.
type CodexState struct {
	ThreadID string
	// Workspace is the original session metadata path. Resume receives an
	// explicit destination cwd; the opaque original history is not rewritten.
	Workspace string
	Path      string
	Rollout   []byte
	// Bases are the rollouts that this one continues, nearest first: a fork's,
	// or the thread's own after the person went back. Rollout then holds only
	// what came after them.
	Bases []CodexBase `json:",omitempty"`
	// InterruptedTurn is the final turn when a deadline stopped it before
	// Codex recorded its end (UnendedTurn).
	InterruptedTurn string `json:",omitempty"`
}

// CodexBase is one rollout that another continues.
type CodexBase struct {
	// ThreadID is the rollout's own ID, which its thread shares unless the
	// person went back.
	ThreadID string
	Path     string
	Rollout  []byte
}

// codexMaxBases bounds the files that a restore writes and syncs one by one,
// so that a home of tiny rollouts can't hold one for long. Each time the person
// goes back adds a rollout. Codex starts each with its instructions, about
// 28 KiB, so the byte limit ends an ordinary conversation long before. Tests
// replace it.
var codexMaxBases = 4096

// CaptureCodexState selects one native conversation after the supervisor has
// stopped every native writer. An ended-turn marker alone does not prove process stop.
// Only that conversation's rollout and those it was forked from are selected;
// no home or index DB is copied.
// A final row the stopped writer did not finish is left out (stoppedJournal).
func CaptureCodexState(home, threadID string, maxBytes int64) (CodexState, error) {
	return captureCodexState(home, threadID, "", maxBytes)
}

func captureCodexState(home, threadID string, unended UnendedTurn, maxBytes int64) (CodexState, error) {
	state, err := ReadCodexState(home, threadID, maxBytes)
	if err != nil {
		return CodexState{}, err
	}
	state.Rollout = stoppedJournal(state.Rollout)
	var turn string
	state.Workspace, turn, _, err = inspectCodexState(state, maxBytes)
	if errors.Is(err, errCodexUnended) && unended.accepts(turn) {
		state.InterruptedTurn = turn
		state.Workspace, _, _, err = inspectCodexState(state, maxBytes)
	}
	if err != nil {
		return CodexState{}, refusedState(err)
	}
	return state, nil
}

// ReadCodexState reads a conversation's rollout, and those it was forked from,
// as they are: the last row may be half written, and the turn running.
func ReadCodexState(home, threadID string, maxBytes int64) (CodexState, error) {
	if !codexThreadID.MatchString(threadID) || maxBytes <= 0 {
		return CodexState{}, fmt.Errorf("invalid Codex checkpoint selection")
	}
	rollouts, err := CodexRollouts(home)
	if err != nil {
		return CodexState{}, err
	}
	state := CodexState{ThreadID: threadID}
	current, data, err := currentCodexRollout(home, rollouts, threadID, maxBytes)
	if err != nil {
		return CodexState{}, err
	}
	state.Path, state.Rollout = current.Path, data
	byID := make(map[string][]CodexRollout, len(rollouts))
	for _, rollout := range rollouts {
		byID[rollout.ID] = append(byID[rollout.ID], rollout)
	}
	seen := map[string]bool{current.ID: true}
	for left := maxBytes - int64(len(data)); ; left -= int64(len(data)) {
		next := codexMetaOf(data).Base.ThreadID
		if next == "" {
			return state, nil
		}
		if seen[next] {
			return CodexState{}, refusedState(fmt.Errorf("native conversation repeats a rollout it continues"))
		}
		seen[next] = true
		if len(state.Bases) == codexMaxBases {
			return CodexState{}, refusedState(ErrStateTooLarge)
		}
		base := byID[next]
		if len(base) > 1 {
			return CodexState{}, refusedState(errCodexAmbiguous)
		}
		if len(base) == 0 {
			return CodexState{}, refusedState(errCodexUnavailable)
		}
		if data, err = readCodexRollout(home, base[0], left); err != nil {
			return CodexState{}, err
		}
		state.Bases = append(state.Bases, CodexBase{ThreadID: next, Path: base[0].Path, Rollout: stoppedJournal(data)})
	}
}

var (
	errCodexAmbiguous   = errors.New("ambiguous native thread state")
	errCodexUnavailable = errors.New("native thread state is unavailable")
)

// currentCodexRollout reads the rollout that a thread goes on in. That is the
// newest, as Codex chooses it. Once the person went back to the start and
// prompted nothing, it holds no conversation: then it is the one before, so
// that what they said is kept.
func currentCodexRollout(home string, rollouts []CodexRollout, threadID string, maxBytes int64) (CodexRollout, []byte, error) {
	var own []CodexRollout
	for _, rollout := range rollouts {
		if rollout.ThreadID == threadID {
			own = append(own, rollout)
		}
	}
	if len(own) == 0 {
		// The agent can delete its own rollout before it exits.
		return CodexRollout{}, nil, refusedState(errCodexUnavailable)
	}
	slices.SortFunc(own, func(a, b CodexRollout) int { return cmp.Or(cmp.Compare(b.made, a.made), cmp.Compare(b.ID, a.ID)) })
	for i := range own {
		if i > 0 && own[i].ID == own[i-1].ID {
			return CodexRollout{}, nil, refusedState(errCodexAmbiguous)
		}
	}
	for i, rollout := range own {
		data, err := readCodexRollout(home, rollout, maxBytes)
		if err != nil {
			return CodexRollout{}, nil, err
		}
		if i == len(own)-1 || codexMetaOf(data).Base.ThreadID != "" || bytes.Contains(data, []byte(`"`+codexTurnStarted+`"`)) {
			return rollout, data, nil
		}
		maxBytes -= int64(len(data))
	}
	return CodexRollout{}, nil, refusedState(errCodexUnavailable)
}

// readCodexRollout reads one rollout, which maxBytes bounds.
func readCodexRollout(home string, rollout CodexRollout, maxBytes int64) ([]byte, error) {
	name := filepath.Join(home, filepath.FromSlash(rollout.Path))
	info, err := os.Lstat(name)
	if err != nil {
		return nil, stateFileError(err)
	}
	if !info.Mode().IsRegular() {
		return nil, refusedState(fmt.Errorf("native session is not a regular file"))
	}
	if info.Size() > maxBytes {
		return nil, refusedState(ErrStateTooLarge)
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, stateFileError(err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, stateFileError(err)
	}
	if int64(len(data)) > maxBytes {
		return nil, refusedState(ErrStateTooLarge)
	}
	return data, nil
}

// codexThreadMeta is the first row of a rollout, as far as Sproozi reads it.
type codexThreadMeta struct {
	ID      string `json:"id"`
	Version string `json:"cli_version"`
	Cwd     string `json:"cwd"`
	// Source says what started the thread: "cli" for a person at the
	// terminal, "exec" for codex exec, and an object for a subagent, a review
	// or a compaction.
	Source       json.RawMessage `json:"source"`
	ThreadSource string          `json:"thread_source"`
	// Base is where this rollout left the one it continues. Its thread_id is
	// that rollout's ID.
	Base struct {
		ThreadID string `json:"thread_id"`
		End      int    `json:"end_byte_offset"`
	} `json:"history_base"`
}

// codexMetaOf reads a rollout's first row; one that is no session metadata is
// the zero value.
func codexMetaOf(data []byte) codexThreadMeta {
	line, _, _ := bytes.Cut(data, []byte{'\n'})
	var row struct {
		Type    string          `json:"type"`
		Payload codexThreadMeta `json:"payload"`
	}
	if json.Unmarshal(line, &row) != nil || row.Type != "session_meta" {
		return codexThreadMeta{}
	}
	return row.Payload
}

// CodexThreadKind is who a rollout's thread belongs to.
type CodexThreadKind int

const (
	// CodexPerson: a conversation a person opened, in Codex's terminal or
	// through its app server, as with remote control. The app server marks
	// those of its clients "vscode".
	CodexPerson CodexThreadKind = iota
	// CodexSubagent: a thread Codex itself started for another one.
	CodexSubagent
	// CodexOther: any other thread, such as a codex exec the agent ran.
	CodexOther
)

func (m codexThreadMeta) kind() CodexThreadKind {
	var source string
	switch {
	case len(m.Source) != 0 && json.Unmarshal(m.Source, &source) != nil, m.ThreadSource == "subagent":
		return CodexSubagent
	case (source == "" || source == "cli" || source == "vscode") && (m.ThreadSource == "" || m.ThreadSource == "user"):
		return CodexPerson
	}
	return CodexOther
}

// CodexRollout is one rollout in a Codex home. A thread has another each time
// the person goes back in it, and goes on in the newest.
type CodexRollout struct {
	ThreadID string
	// ID is the rollout's own: ThreadID, unless the person went back.
	ID string
	// Superseded: the thread goes on in a newer one.
	Superseded bool
	made       string
	// Path is relative to the home, with slashes.
	Path    string
	Written time.Time
}

// ErrCodexThreads reports a Codex home with more threads than a stop checks.
var ErrCodexThreads = errors.New("codex home holds more threads than can be checked")

// codexMaxRollouts bounds how many files of a Codex home are listed; tests
// replace it. The home starts each visit with one conversation, so people
// don't come near it.
var codexMaxRollouts = 20000

// CodexRollouts lists the rollouts of a Codex home by their names, the one
// written last first, without reading them. It leaves out any other file.
func CodexRollouts(home string) ([]CodexRollout, error) {
	var rollouts []CodexRollout
	files := 0
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return stateFileError(walkErr)
		}
		if files++; files > codexMaxRollouts {
			return refusedState(ErrCodexThreads)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return refusedState(fmt.Errorf("native session symlinks are unsupported"))
		}
		relative, err := filepath.Rel(home, name)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		made, thread, id, ok := codexRolloutNames(relative)
		if entry.IsDir() || !ok {
			return nil
		}
		if !entry.Type().IsRegular() {
			return refusedState(fmt.Errorf("native session is not a regular file"))
		}
		info, err := entry.Info()
		if err != nil {
			return stateFileError(err)
		}
		rollouts = append(rollouts, CodexRollout{ThreadID: thread, ID: id, made: made, Path: relative, Written: info.ModTime()})
		return nil
	})
	newest := map[string]CodexRollout{}
	for _, rollout := range rollouts {
		if rollout.after(newest[rollout.ThreadID]) {
			newest[rollout.ThreadID] = rollout
		}
	}
	for i, rollout := range rollouts {
		rollouts[i].Superseded = newest[rollout.ThreadID].after(rollout)
	}
	slices.SortStableFunc(rollouts, func(a, b CodexRollout) int { return b.Written.Compare(a.Written) })
	return rollouts, err
}

// after reports that a thread's rollout r was made after b, by the rule Codex
// finds a thread's current one with.
func (r CodexRollout) after(b CodexRollout) bool {
	return cmp.Or(cmp.Compare(r.made, b.made), cmp.Compare(r.ID, b.ID)) > 0
}

// codexMetaMaxBytes bounds a rollout's first row, which holds the base
// instructions: about 22 KiB.
const codexMetaMaxBytes = 1 << 20

// ReadCodexThreadKind reads who started a rollout's thread from its first row,
// and how many bytes that took. known is false while that row is incomplete.
func ReadCodexThreadKind(home string, rollout CodexRollout) (kind CodexThreadKind, known bool, read int, err error) {
	file, err := os.Open(filepath.Join(home, filepath.FromSlash(rollout.Path)))
	if err != nil {
		return 0, false, 0, stateFileError(err)
	}
	defer func() { _ = file.Close() }()
	line, err := bufio.NewReader(io.LimitReader(file, codexMetaMaxBytes)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, false, 0, stateFileError(err)
	}
	if err != nil {
		return 0, false, len(line), nil
	}
	meta := codexMetaOf(line)
	if meta.ID != rollout.ThreadID {
		return CodexOther, true, len(line), nil
	}
	return meta.kind(), true, len(line), nil
}

// codexTailBytes is how much of a rollout's end shows how its last turn went:
// the row that ends a turn is the last or close to it.
const codexTailBytes = 64 << 10

// CodexLastTurn reports when a thread's last turn began, zero if it had none,
// and whether it still runs, which is so unless the rollout shows its end. A
// turn with no date began when the rollout was last written. long is how much
// it read when that turn is longer than the end of a rollout it reads first.
func CodexLastTurn(home string, rollout CodexRollout, maxBytes int64) (began time.Time, running bool, long int64, err error) {
	file, err := os.Open(filepath.Join(home, filepath.FromSlash(rollout.Path)))
	if err != nil {
		return time.Time{}, false, long, stateFileError(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return time.Time{}, false, long, stateFileError(err)
	}
	ended := false
	for _, size := range []int64{codexTailBytes, maxBytes} {
		from := max(0, info.Size()-size)
		data, err := io.ReadAll(io.NewSectionReader(file, from, size))
		if err != nil {
			return time.Time{}, false, long, stateFileError(err)
		}
		if from > 0 {
			_, data, _ = bytes.Cut(data, []byte{'\n'})
		}
		if size > codexTailBytes {
			long = int64(len(data))
		}
		started, date, running := codexTailTurn(data)
		ended = !running
		if started && date.IsZero() {
			date = rollout.Written
		}
		if started || from == 0 {
			return date, started && running, long, nil
		}
	}
	return rollout.Written, !ended, long, nil
}

// codexTailTurn reads the end of a rollout: whether a turn starts in it, when
// the last one did, and whether it still runs, which is so when neither its
// start nor its end shows.
func codexTailTurn(rows []byte) (started bool, date time.Time, running bool) {
	unknown := true
	for line := range bytes.SplitSeq(rows, []byte{'\n'}) {
		var row struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type string `json:"type"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil || row.Type != codexEvent {
			continue
		}
		switch row.Payload.Type {
		case codexTurnStarted:
			started, running, unknown = true, true, false
			date, _ = time.Parse(time.RFC3339, row.Timestamp)
		case codexTurnComplete, codexTurnAborted:
			running, unknown = false, false
		}
	}
	return started, date, running || unknown
}

// captureCodex is Codex's Harness.CaptureState; Codex finds its rollout by
// thread wherever the workspace was.
func captureCodex(home, _, threadID string, unended UnendedTurn, maxBytes int64) (ConversationState, error) {
	return capturedState(captureCodexState(home, threadID, unended, maxBytes))
}

// Interrupted is the turn a deadline stopped before Codex recorded its end.
func (s CodexState) Interrupted() string { return s.InterruptedTurn }

// Kind is NativeCodex.
func (s CodexState) Kind() NativeKind { return NativeCodex }

// Thread is the harness conversation ID (`threadId`).
func (s CodexState) Thread() string { return s.ThreadID }

// Size is the length of the rollout and of those it was forked from.
func (s CodexState) Size() int {
	size := len(s.Rollout)
	for _, base := range s.Bases {
		size += len(base.Rollout)
	}
	return size
}

// history is the whole conversation: each base's rows up to where
// the next one left it, then its own. A rollout alone is returned as it is.
func (s CodexState) history() ([]byte, error) {
	parts, next := [][]byte{s.Rollout}, codexMetaOf(s.Rollout).Base
	for _, base := range s.Bases {
		if next.ThreadID != base.ThreadID || next.End <= 0 || next.End > len(base.Rollout) ||
			base.Rollout[next.End-1] != '\n' {
			return nil, refusedState(fmt.Errorf("native fork does not continue its base"))
		}
		parts = append(parts, base.Rollout[:next.End])
		next = codexMetaOf(base.Rollout).Base
	}
	if next.ThreadID != "" {
		return nil, refusedState(fmt.Errorf("native fork lacks its base"))
	}
	if len(parts) == 1 {
		return s.Rollout, nil
	}
	slices.Reverse(parts)
	return bytes.Join(parts, nil), nil
}

// FinalTurn is EndedCodexTurn's turn, completed or not: Codex resumes both.
func (s CodexState) FinalTurn(maxBytes int64) (string, error) {
	turn, _, err := EndedCodexTurn(s, maxBytes)
	return turn, err
}

// Restore is RestoreCodexState; the rollout's path does not depend on the
// workspace.
func (s CodexState) Restore(home, _ string, maxBytes int64) error {
	return RestoreCodexState(home, s, maxBytes)
}

// ValidateContinuity is ValidateCodexContinuity: Codex keeps the approved
// instructions it started with in its rollout.
func (s CodexState) ValidateContinuity(instructionDigest string, maxBytes int64) error {
	return ValidateCodexContinuity(s, instructionDigest, maxBytes)
}

// codexEvent is the rollout row type of Codex's events, and the others are the
// events that start and end a turn.
const (
	codexEvent        = "event_msg"
	codexTurnStarted  = "task_started"
	codexTurnComplete = "task_complete"
	codexTurnAborted  = "turn_aborted"
)

// FinalText is the last last_agent_message a task_complete event without an
// error carries: a turn that failed gave no answer, nor did a compaction or a
// "!" command, which Codex records as turns.
func (s CodexState) FinalText(maxBytes int64) (string, error) {
	if _, err := s.FinalTurn(maxBytes); err != nil {
		return "", err
	}
	history, err := s.history()
	if err != nil {
		return "", err
	}
	var text string
	for line := range bytes.SplitSeq(history, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				Type  string          `json:"type"`
				Last  string          `json:"last_agent_message"`
				Error json.RawMessage `json:"error"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) == nil && row.Type == codexEvent && row.Payload.Type == codexTurnComplete &&
			!codexTurnFailed(row.Payload.Error) {
			text = cmp.Or(row.Payload.Last, text)
		}
	}
	return text, nil
}

// codexTurnFailed reports a task_complete event's error: the turn ended, as
// on a provider error or a spent budget, without completing.
func codexTurnFailed(failure json.RawMessage) bool {
	return len(failure) > 0 && !bytes.Equal(bytes.TrimSpace(failure), []byte("null"))
}

// EndedCodexTurn returns the rollout's final turn once a row records its end,
// and whether it completed. Codex ends a turn with task_complete, which
// carries an error when the turn failed, or with turn_aborted when the user
// interrupted it. It resumes a rollout that ends in any of them, with the
// turn's prompt and settled tool calls in its history (ADR 0035). A turn with
// none of these rows is still running, whatever else follows its start. The
// supervisor must separately block input and confirm native
// process/descendant termination.
func EndedCodexTurn(state CodexState, maxBytes int64) (turn string, completed bool, err error) {
	if _, turn, completed, err = inspectCodexState(state, maxBytes); err != nil {
		return "", false, err
	}
	return turn, completed, nil
}

// RestoreCodexState installs only conversation data into a prepared native home.
// The caller owns that home exclusively until activation and supplies fresh
// trusted configuration separately. Existing conversation files are never replaced.
func RestoreCodexState(home string, state CodexState, maxBytes int64) error {
	if _, _, _, err := inspectCodexState(state, maxBytes); err != nil {
		return err
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("native home must be an owned directory")
	}
	files := []CodexBase{{Path: state.Path, Rollout: state.Rollout}}
	files = append(files, state.Bases...)
	for _, file := range slices.Backward(files) {
		// The conversation itself is written last.
		if err = stateDirectories(home, path.Dir(file.Path), true, "unsafe native restore directory"); err != nil {
			return err
		}
		if err = writeStateFile(filepath.Join(home, filepath.FromSlash(file.Path)), file.Rollout); err != nil {
			return err
		}
	}
	return nil
}

// errCodexUnended reports a rollout with no end of its final turn.
var errCodexUnended = errors.New("native state has no ended final turn")

// inspectCodexState returns the rollout's workspace, its final turn, which
// has ended, and whether that turn completed. It reads the first row, which
// names the thread, and the events that start and end a turn; every other row
// is opaque history.
func inspectCodexState(state CodexState, maxBytes int64) (workspace, turn string, completed bool, err error) {
	if err := validateCodexSelection(state, maxBytes); err != nil {
		return "", "", false, err
	}
	meta := codexMetaOf(state.Rollout)
	if meta.ID != state.ThreadID || meta.Version == "" || (!path.IsAbs(meta.Cwd) && !filepath.IsAbs(meta.Cwd)) {
		return "", "", false, refusedState(fmt.Errorf("incompatible native session metadata"))
	}
	history, err := state.history()
	if err != nil {
		return "", "", false, err
	}
	ended := false
	for line := range bytes.SplitSeq(history, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event map[string]json.RawMessage
		if err := json.Unmarshal(line, &event); err != nil {
			return "", "", false, refusedState(fmt.Errorf("malformed native rollout: %w", err))
		}
		var kind string
		var value struct {
			Type  string          `json:"type"`
			Turn  string          `json:"turn_id"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(event["type"], &kind) != nil || kind != codexEvent || json.Unmarshal(event["payload"], &value) != nil {
			continue
		}
		// An end that doesn't name the running turn proves no end of it.
		switch value.Type {
		case codexTurnStarted:
			turn, ended, completed = value.Turn, false, false
		case codexTurnComplete:
			if turn != "" && value.Turn == turn {
				ended, completed = true, !codexTurnFailed(value.Error)
			}
		case codexTurnAborted:
			if turn != "" && value.Turn == turn {
				ended, completed = true, false
			}
		}
	}
	if state.Workspace != "" && state.Workspace != meta.Cwd {
		return "", "", false, errors.New("incompatible native session metadata")
	}
	if !ended && (turn == "" || turn != state.InterruptedTurn) {
		return meta.Cwd, turn, false, errCodexUnended
	}
	return meta.Cwd, turn, completed, nil
}

func validateCodexSelection(state CodexState, maxBytes int64) error {
	if maxBytes <= 0 || int64(state.Size()) > maxBytes || len(state.Bases) > codexMaxBases {
		return fmt.Errorf("invalid or oversized native checkpoint")
	}
	_, thread, id, ok := codexRolloutNames(state.Path)
	if !ok {
		return fmt.Errorf("invalid native checkpoint path")
	}
	if thread != state.ThreadID {
		return fmt.Errorf("native path does not identify selected thread")
	}
	seen := map[string]bool{}
	for _, file := range append([]CodexBase{{ThreadID: id, Path: state.Path, Rollout: state.Rollout}}, state.Bases...) {
		_, _, id, ok = codexRolloutNames(file.Path)
		if !ok {
			return fmt.Errorf("invalid native checkpoint path")
		}
		if id != file.ThreadID {
			return fmt.Errorf("native path does not identify its rollout")
		}
		if len(file.Rollout) == 0 || seen[id] {
			return refusedState(fmt.Errorf("invalid or oversized native checkpoint"))
		}
		seen[id] = true
	}
	return nil
}
