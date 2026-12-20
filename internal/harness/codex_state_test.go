package harness

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

const nativeThread = "01a126e8-288d-7350-9b52-627e16048343"

func completedNativeState() CodexState {
	return CodexState{
		ThreadID: nativeThread,
		Path:     "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + nativeThread + ".jsonl",
		Rollout: []byte(`{"type":"session_meta","payload":{"id":"01a126e8-288d-7350-9b52-627e16048343","cli_version":"0.161.0","cwd":"/workspace"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-one"}}
{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"amber-otter-481"}]}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-one"}}
`),
	}
}

func TestCodexConversationCapture(t *testing.T) {
	source := testutil.PrivateDir(t)
	state := completedNativeState()
	if err := writeCodexState(source, state); err != nil {
		t.Fatal(err)
	}
	captured, err := CaptureCodexState(source, nativeThread, 8192)
	if err != nil {
		t.Fatal(err)
	}
	turn, _, err := EndedCodexTurn(captured, 8192)
	if err != nil || turn != "turn-one" || captured.Workspace != "/workspace" || string(captured.Rollout) != string(state.Rollout) {
		t.Fatalf("unexpected checkpoint: %+v, turn=%q, err=%v", captured, turn, err)
	}
}

func TestCodexIncompleteAndIncompatibleStateRejected(t *testing.T) {
	for _, change := range []func(*CodexState){
		func(s *CodexState) { s.Path = "sessions/x" },
		func(s *CodexState) { s.Path = "../" + s.Path },
		func(s *CodexState) { s.Rollout = []byte(strings.ReplaceAll(string(s.Rollout), "0.161.0", "")) },
		func(s *CodexState) {
			s.Rollout = append(s.Rollout, []byte(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"pending"}}`)...)
		},
		func(s *CodexState) { s.Workspace = "/different" },
		func(s *CodexState) { s.ThreadID = "00000000-0000-0000-0000-000000000000" },
	} {
		state := completedNativeState()
		change(&state)
		if _, err := state.FinalTurn(8192); err == nil {
			t.Fatalf("accepted incompatible state: %+v", state)
		}
	}
	state := completedNativeState()
	if _, _, err := EndedCodexTurn(state, 32); err == nil {
		t.Fatal("oversized state accepted")
	}
}

func TestCodexCaptureUsesStateContractNotClientVersion(t *testing.T) {
	state := completedNativeState()
	state.Rollout = []byte(strings.ReplaceAll(string(state.Rollout), "0.161.0", "upstream-default"))
	home := testutil.PrivateDir(t)
	if err := writeCodexState(home, state); err != nil {
		t.Fatal(err)
	}
	restored, err := CaptureCodexState(home, nativeThread, 8192)
	if err != nil || string(restored.Rollout) != string(state.Rollout) {
		t.Fatalf("changed client version lost conversation: %v", err)
	}
}
