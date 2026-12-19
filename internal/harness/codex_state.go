package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
)

var codexThreadID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var codexRolloutPath = regexp.MustCompile(`^sessions/[0-9]{4}/[0-9]{2}/[0-9]{2}/rollout-[0-9T-]+-[0-9a-f-]+\.jsonl$`)

// CodexState contains conversation data, never authority. Launch configuration,
// authentication, hooks and plugins must be generated independently on restore.
type CodexState struct {
	ThreadID string
	// Workspace is the original session metadata path. Resume receives an
	// explicit destination cwd; the opaque original history is not rewritten.
	Workspace string
	Path      string
	Rollout   []byte
}

// CaptureCodexState selects one native rollout after the supervisor has stopped
// every native writer. An ended-turn marker alone does not prove process stop.
// Only the selected native session file is selected; no home or index DB is copied.
// A final row the stopped writer did not finish is left out (stoppedJournal).
func CaptureCodexState(home, threadID string, maxBytes int64) (CodexState, error) {
	if !codexThreadID.MatchString(threadID) || maxBytes <= 0 {
		return CodexState{}, fmt.Errorf("invalid Codex checkpoint selection")
	}
	root := filepath.Join(home, "sessions")
	var result CodexState
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return stateFileError(walkErr)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return refusedState(fmt.Errorf("native session symlinks are unsupported"))
		}
		if entry.IsDir() || filepath.Ext(name) != ".jsonl" {
			return nil
		}
		if !bytes.HasSuffix([]byte(filepath.Base(name)), []byte("-"+threadID+".jsonl")) {
			return nil
		}
		if result.ThreadID != "" {
			return refusedState(fmt.Errorf("ambiguous native thread state"))
		}
		info, err := entry.Info()
		if err != nil {
			return stateFileError(err)
		}
		if !info.Mode().IsRegular() || info.Size() > maxBytes {
			return refusedState(fmt.Errorf("native state exceeds checkpoint limit"))
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return stateFileError(err)
		}
		if int64(len(data)) > maxBytes {
			return refusedState(fmt.Errorf("native state exceeds checkpoint limit"))
		}
		relative, err := filepath.Rel(home, name)
		if err != nil {
			return err
		}
		result = CodexState{ThreadID: threadID, Path: filepath.ToSlash(relative), Rollout: stoppedJournal(data)}
		workspace, _, _, err := inspectCodexState(result, maxBytes)
		result.Workspace = workspace
		return refusedState(err)
	})
	if err != nil {
		return CodexState{}, err
	}
	if result.ThreadID == "" {
		// The agent can delete its own rollout before it exits.
		return CodexState{}, refusedState(fmt.Errorf("native thread state is unavailable"))
	}
	return result, nil
}

// captureCodex is Codex's Harness.CaptureState; Codex finds its rollout by
// thread wherever the workspace was.
func captureCodex(home, _, threadID string, maxBytes int64) (ConversationState, error) {
	return capturedState(CaptureCodexState(home, threadID, maxBytes))
}

// Kind is NativeCodex.
func (s CodexState) Kind() NativeKind { return NativeCodex }

// Thread is the harness conversation ID (`threadId`).
func (s CodexState) Thread() string { return s.ThreadID }

// Size is the rollout's length.
func (s CodexState) Size() int { return len(s.Rollout) }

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

// codexEvent is the rollout row type of Codex's events.
const codexEvent = "event_msg"

// FinalText is the last_agent_message of the rollout's last task_complete
// event without an error: a turn that failed gave no answer.
func (s CodexState) FinalText(maxBytes int64) (string, error) {
	if _, err := s.FinalTurn(maxBytes); err != nil {
		return "", err
	}
	var text string
	for line := range bytes.SplitSeq(s.Rollout, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				Type  string          `json:"type"`
				Last  string          `json:"last_agent_message"`
				Error json.RawMessage `json:"error"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) == nil && row.Type == codexEvent && row.Payload.Type == "task_complete" &&
			!codexTurnFailed(row.Payload.Error) {
			text = row.Payload.Last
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
// turn's prompt and settled tool calls in its history (ADR 0097). A turn with
// none of these rows is still running, whatever else follows its start. The
// supervisor must separately block input and confirm native
// process/descendant termination.
func EndedCodexTurn(state CodexState, maxBytes int64) (turn string, completed bool, err error) {
	_, turn, completed, err = inspectCodexState(state, maxBytes)
	return turn, completed, err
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
	dir := home
	parts := bytes.SplitSeq([]byte(path.Dir(state.Path)), []byte{'/'})
	for part := range parts {
		dir = filepath.Join(dir, string(part))
		if err = os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe native restore directory")
		}
	}
	return writeStateFile(filepath.Join(home, filepath.FromSlash(state.Path)), state.Rollout)
}

// inspectCodexState returns the rollout's workspace, its final turn, which
// has ended, and whether that turn completed.
func inspectCodexState(state CodexState, maxBytes int64) (workspace, turn string, completed bool, err error) {
	if err := validateCodexSelection(state, maxBytes); err != nil {
		return "", "", false, err
	}
	meta, ended := false, false
	for line := range bytes.SplitSeq(state.Rollout, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return "", "", false, fmt.Errorf("malformed native rollout: %w", err)
		}
		switch event.Type {
		case "session_meta":
			var value struct {
				ID      string `json:"id"`
				Version string `json:"cli_version"`
				Cwd     string `json:"cwd"`
			}
			if err := json.Unmarshal(event.Payload, &value); err != nil || meta || value.ID != state.ThreadID || value.Version == "" || (!path.IsAbs(value.Cwd) && !filepath.IsAbs(value.Cwd)) {
				return "", "", false, fmt.Errorf("incompatible native session metadata")
			}
			workspace, meta = value.Cwd, true
		case "event_msg":
			var value struct {
				Type  string          `json:"type"`
				Turn  string          `json:"turn_id"`
				Error json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(event.Payload, &value); err != nil {
				return "", "", false, fmt.Errorf("malformed native event")
			}
			switch value.Type {
			case "task_started":
				turn, ended, completed = value.Turn, false, false
			case "task_complete":
				if turn == "" || value.Turn != turn {
					return "", "", false, fmt.Errorf("unmatched native turn completion")
				}
				ended, completed = true, !codexTurnFailed(value.Error)
			case "turn_aborted":
				// An abort that doesn't name the turn proves no end of it.
				ended, completed = turn != "" && value.Turn == turn, false
			}
		}
	}
	if !meta || !ended || (state.Workspace != "" && state.Workspace != workspace) {
		return "", "", false, fmt.Errorf("native state has no ended final turn")
	}
	return workspace, turn, completed, nil
}

func validateCodexSelection(state CodexState, maxBytes int64) error {
	if !codexThreadID.MatchString(state.ThreadID) || maxBytes <= 0 || len(state.Rollout) == 0 || int64(len(state.Rollout)) > maxBytes {
		return fmt.Errorf("invalid or oversized native checkpoint")
	}
	clean := filepath.ToSlash(filepath.Clean(state.Path))
	if clean != state.Path || filepath.IsAbs(state.Path) || !codexRolloutPath.MatchString(clean) {
		return fmt.Errorf("invalid native checkpoint path")
	}
	if !bytes.HasSuffix([]byte(clean), []byte("-"+state.ThreadID+".jsonl")) {
		return fmt.Errorf("native path does not identify selected thread")
	}
	return nil
}
