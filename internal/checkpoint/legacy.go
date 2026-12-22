package checkpoint

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// legacyVersion is what 0.3 wrote.
const legacyVersion = 2

type codexArtifact struct {
	Version   int                `json:"version"`
	Native    harness.CodexState `json:"native"`
	Workspace []byte             `json:"workspace"`
}

type nativeArtifact struct {
	Version   int                   `json:"version"`
	Harness   harness.NativeKind    `json:"harness"`
	Codex     *harness.CodexState   `json:"codex,omitempty"`
	Claude    *harness.ClaudeState  `json:"claude,omitempty"`
	Copilot   *harness.CopilotState `json:"copilot,omitempty"`
	Workspace []byte                `json:"workspace"`
}

// maxLegacy is the most that a release before 0.4.0 could save.
const maxLegacy = 256 << 20

// isLegacy reports what those releases saved: a JSON object, or the plain tar of a
// workspace. This file goes at 1.0.
func isLegacy(from *bufio.Reader) (bool, error) {
	const oldWorkspace = "manifest.json\x00"
	start, err := from.Peek(len(oldWorkspace))
	if len(start) == 0 {
		return false, fmt.Errorf("checkpoint: empty saved session: %w", err)
	}
	return start[0] == '{' || string(start) == oldWorkspace, nil
}

// readLegacy gives an old saved session as an archive of this version. It holds the
// one conversation that was saved then.
func readLegacy(from io.Reader) (io.ReadCloser, error) {
	data, err := io.ReadAll(io.LimitReader(from, maxLegacy+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLegacy {
		return nil, errArtifactTooLarge
	}
	c := Contents{}
	files := data
	if data[0] == '{' {
		old, err := decodeArtifact(data)
		if err != nil {
			return nil, fmt.Errorf("checkpoint: invalid artifact: %w", err)
		}
		state, err := old.state()
		if err != nil {
			return nil, err
		}
		c.Harness, files = old.Harness, old.Workspace
		if c.Open, err = openOf(state); err != nil {
			return nil, err
		}
		for _, f := range old.files() {
			c.chats = append(c.chats, chatFile{path: f.Path, chat: c.Open.ThreadID, size: int64(len(f.Rollout)), written: time.Now(),
				open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.Rollout)), nil }})
		}
	}
	if c.Workspace, err = workspace.FromLegacy(files); err != nil {
		return nil, err
	}
	archive, out := io.Pipe()
	go func() {
		_, err := c.writeTar(context.Background(), out, 4*maxLegacy)
		_ = out.CloseWithError(err)
	}()
	return archive, nil
}

// state returns the artifact's one native state, refusing none, more than
// one, or one of another kind than Harness.
func (a nativeArtifact) state() (harness.ConversationState, error) {
	var states []harness.ConversationState
	if a.Codex != nil {
		states = append(states, *a.Codex)
	}
	if a.Claude != nil {
		states = append(states, *a.Claude)
	}
	if a.Copilot != nil {
		states = append(states, *a.Copilot)
	}
	if len(states) != 1 || states[0].Kind() != a.Harness {
		return nil, errors.New("checkpoint: inconsistent native harness state")
	}
	return states[0], nil
}

func decodeArtifact(data []byte) (nativeArtifact, error) {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return nativeArtifact{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var artifact nativeArtifact
	switch header.Version {
	case 1:
		var old codexArtifact
		if err := decoder.Decode(&old); err != nil {
			return artifact, err
		}
		artifact = nativeArtifact{Version: legacyVersion, Harness: harness.NativeCodex, Codex: &old.Native, Workspace: old.Workspace}
	case legacyVersion:
		if err := decoder.Decode(&artifact); err != nil {
			return artifact, err
		}
	default:
		return artifact, errors.New("checkpoint: unsupported artifact version")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return artifact, errors.New("checkpoint: trailing artifact data")
	}
	return artifact, nil
}

// openOf describes the conversation that was open.
func openOf(state harness.ConversationState) (Open, error) {
	const most = 1 << 40
	turn, err := state.FinalTurn(most)
	if err != nil {
		return Open{}, err
	}
	text, err := state.FinalText(most)
	if err != nil {
		return Open{}, err
	}
	o := Open{ThreadID: state.Thread(), TurnID: harness.Printable(turn, maxTurn), Interrupted: turn != "" && state.Interrupted() == turn, FinalText: text}
	if len(text) > maxFinalText {
		o.FinalText, o.FinalTextCut = strings.ToValidUTF8(text[:maxFinalText], ""), true
	}
	return o, nil
}

// files are the paths and contents of an old artifact's conversation.
func (a nativeArtifact) files() []harness.CodexBase {
	switch {
	case a.Codex != nil:
		return append([]harness.CodexBase{{Path: a.Codex.Path, Rollout: a.Codex.Rollout}}, a.Codex.Bases...)
	case a.Claude != nil:
		return []harness.CodexBase{{Path: a.Claude.Path, Rollout: a.Claude.Transcript}}
	case a.Copilot != nil:
		name, err := harness.CopilotEventsPath(a.Copilot.ThreadID)
		if err != nil {
			return nil
		}
		return []harness.CodexBase{{Path: name, Rollout: a.Copilot.Events}}
	}
	return nil
}
