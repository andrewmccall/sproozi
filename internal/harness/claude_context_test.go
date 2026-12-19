package harness

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Native TUI chain and metadata captured from the local fixture. Opaque context
// payloads are elided; real native resume is checked by the movement driver.
func contextClaudeState(t *testing.T) ClaudeState {
	t.Helper()
	data, err := os.ReadFile("testdata/claude-context-transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	id := "a43e3996-4a2a-4d1d-9a36-3bfe3e19a667"
	path, err := ClaudeProjectPath("/workspace/session/workspace", id)
	if err != nil {
		t.Fatal(err)
	}
	return ClaudeState{ThreadID: id, Workspace: "/workspace/session/workspace", Path: path, Transcript: data}
}

func TestClaudeContextRecordsPreserveSelectedAssistantLeaf(t *testing.T) {
	state := contextClaudeState(t)
	leaf, err := claudeLeaf(state, 1<<20)
	if err != nil || leaf != "4bbd9195-8dac-47c9-b201-fabb1d4f24bd" {
		t.Fatalf("native context changed assistant leaf: %q %v", leaf, err)
	}
	home := testutil.PrivateDir(t)
	if err = RestoreClaudeState(home, state.Workspace, state, 1<<20); err != nil {
		t.Fatal(err)
	}
	restored, err := CaptureClaudeState(home, state.Workspace, state.ThreadID, 1<<20)
	if err != nil || !bytes.Equal(restored.Transcript, state.Transcript) {
		t.Fatalf("native history changed: %v", err)
	}
}

func TestClaudeContextUnfinishedOrForeign(t *testing.T) {
	for name, pair := range map[string][2]string{
		"foreign message": {`"sessionId":"a43e3996-4a2a-4d1d-9a36-3bfe3e19a667","version"`, `"sessionId":"26386254-894d-4504-9bac-23ab929077cd","version"`},
		"unresolved tool": {`"content":[{"type":"text","text":"CLAUDE_FIRST_COMPLETE"}]`, `"content":[{"type":"tool_use","id":"toolu_pending","name":"Bash","input":{"command":"printf fixture","run_in_background":false}}]`},
	} {
		t.Run(name, func(t *testing.T) {
			state := contextClaudeState(t)
			changed := bytes.Replace(state.Transcript, []byte(pair[0]), []byte(pair[1]), 1)
			if bytes.Equal(changed, state.Transcript) {
				t.Fatal("fixture mutation did not match")
			}
			state.Transcript = changed
			if _, err := claudeLeaf(state, 1<<20); err == nil {
				t.Fatal("invalid native context accepted")
			}
		})
	}
}

func resumedContextClaudeState(t *testing.T) ClaudeState {
	t.Helper()
	state := contextClaudeState(t)
	data, err := os.ReadFile("testdata/claude-resumed-context-transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	state.ThreadID = "f024f057-bc07-42c7-b658-09327e5551fe"
	state.Path, err = ClaudeProjectPath(state.Workspace, state.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	state.Transcript = data
	return state
}

func TestClaudeResumedContextAndRequestCachesPreserveBashLeaf(t *testing.T) {
	state := resumedContextClaudeState(t)
	leaf, err := claudeLeaf(state, 1<<20)
	if err != nil || leaf != "be2e538e-cdc0-4111-81bb-eee6623e4f44" {
		t.Fatalf("resumed context changed leaf: %q %v", leaf, err)
	}
}

func TestClaudeCachedToolResultCannotResolvePrimaryCall(t *testing.T) {
	state := resumedContextClaudeState(t)
	var rows, cached []byte
	for line := range bytes.Lines(state.Transcript) {
		if bytes.Contains(line, []byte(`"type":"api-request-blob"`)) && bytes.Contains(line, []byte("tool_result")) {
			cached = line
		}
	}
	for line := range bytes.Lines(state.Transcript) {
		rows = append(rows, line...)
		if bytes.Contains(line, []byte(`"type":"tool_use"`)) && bytes.Contains(line, []byte(`"parentUuid"`)) {
			break
		}
	}
	if len(cached) == 0 || len(rows) == len(state.Transcript) {
		t.Fatal("fixture lacks genuine Bash and cache records")
	}
	state.Transcript = append(rows, cached...)
	if _, err := claudeLeaf(state, 1<<20); !errors.Is(err, ErrClaudeUnsettled) {
		t.Fatalf("cached tool result ended the call: %v", err)
	}
}

// A loaded plugin skill makes Claude Code record its skill listing as context.
// It carries no conversation or tool content and must not block a checkpoint.
func TestClaudeSkillListingIsContext(t *testing.T) {
	state := contextClaudeState(t)
	changed := bytes.Replace(state.Transcript, []byte(`"type":"environment"`), []byte(`"type":"skill_listing"`), 1)
	if bytes.Equal(changed, state.Transcript) {
		t.Fatal("fixture mutation did not match")
	}
	state.Transcript = changed
	if leaf, err := claudeLeaf(state, 1<<20); err != nil || leaf != "4bbd9195-8dac-47c9-b201-fabb1d4f24bd" {
		t.Fatalf("skill listing changed the assistant leaf: %q %v", leaf, err)
	}
}

// Claude Code 2.1.302 caches system-prompt request blocks with role "system"
// from a conversation's second request. Rejecting them made every stop after
// a second request wait forever; they stay outside the primary chain.
func TestClaudeSystemRequestCacheKeepsLeaf(t *testing.T) {
	state := resumedContextClaudeState(t)
	blob := `{"type":"api-request-blob","sessionId":"` + state.ThreadID + `","hash":` +
		`"f2b07e4bba62feaf145e728a60dd8353b68e79ef96129409521e2e798c150036",` +
		`"message":{"role":"system","content":"# Environment\nYou have been invoked in the following environment."}}` + "\n"
	state.Transcript = append(bytes.Clone(state.Transcript), blob...)
	leaf, err := claudeLeaf(state, 1<<20)
	if err != nil || leaf != "be2e538e-cdc0-4111-81bb-eee6623e4f44" {
		t.Fatalf("system request cache changed leaf: %q %v", leaf, err)
	}
}
