package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

const claudeMobilityID = "1b5815b2-a537-4f86-a591-39405edfdd85"
const claudeMobilityWorkspace = "/workspace/session/workspace"
const claudeMobilityLeaf = "9fb36aec-a07e-4849-8d15-fa85b00e1940"

func claudeMobilityFixture(t *testing.T) ClaudeState {
	t.Helper()
	// Exact production Docker -> Kubernetes selected transcript, captured after
	// a genuine foreground Bash effect and Stop. All content is fixture data.
	data, err := os.ReadFile("testdata/claude-2.1.27-mobility-retry.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != "dc7422b4707e2757a73a87bc53592d707705a1b49da7fc8047079766169e9576" {
		t.Fatal("captured native transcript changed")
	}
	path, err := ClaudeProjectPath(claudeMobilityWorkspace, claudeMobilityID)
	if err != nil {
		t.Fatal(err)
	}
	return ClaudeState{ThreadID: claudeMobilityID, Workspace: claudeMobilityWorkspace, Path: path, Transcript: data}
}

func TestClaudeActualMobilityTranscriptAfterRecoveredRetry(t *testing.T) {
	state := claudeMobilityFixture(t)
	leaf, err := claudeLeaf(state, 16384)
	if err != nil || leaf != claudeMobilityLeaf {
		t.Fatalf("actual recovered native turn: leaf=%s error=%v", leaf, err)
	}
	rows := bytes.Split(state.Transcript, []byte{'\n'})
	// The API retry is row 11; it cannot reuse the first turn's assistant leaf.
	state.Transcript = append(bytes.Join(rows[:12], []byte{'\n'}), '\n')
	if _, err = claudeLeaf(state, 16384); err == nil {
		t.Fatal("API retry reused an earlier completed assistant leaf")
	}
}
