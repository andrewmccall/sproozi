package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// A stop that can't save the session is refused before it begins: one in an agent
// image before 0.4.0 that has no conversation yet, or whose supervisor lost Claude's
// chat to /clear, which nothing can end. A task has none to keep. That image's
// supervisor names no Copilot conversation while the visit runs, nor Claude Code's
// once input followed its turn: a stop of those goes on and saves the turns.
func TestNativeDialogRefusesAStopThatCouldSaveNothing(t *testing.T) {
	const thread = "01a126e8-288d-7350-9b52-627e16048343"
	saves := &NativeCompletion{Observation: NativeSavesAlways}
	for name, tc := range map[string]struct {
		reply NativeReply
		kind  NativeKind
		task  bool
		want  string
		err   error
	}{
		"earlier image, after /clear": {reply: NativeReply{Completion: &NativeCompletion{Rejected: olderImageCleared}},
			err: ErrOlderImageChat},
		"earlier image, no conversation":        {reply: NativeReply{}, kind: NativeCodex, want: nativeFirstTurn},
		"earlier image, Claude before a prompt": {reply: NativeReply{Completion: &NativeCompletion{}}, want: nativeFirstTurn},
		"earlier image, Claude, input after a turn": {
			reply: NativeReply{Completion: &NativeCompletion{Started: true, Completed: true, PromptGeneration: 1, InputGeneration: 2}}},
		"earlier image, Copilot, unnamed":        {reply: NativeReply{}, kind: NativeCopilot},
		"earlier image, a conversation":          {reply: NativeReply{ThreadID: thread}},
		"earlier image, a task":                  {reply: NativeReply{}, task: true},
		"this release, no conversation":          {reply: NativeReply{Completion: saves}},
		"this release, a dialog and no thread":   {reply: NativeReply{Completion: saves, Waiting: "an open dialog"}, want: "an open dialog"},
		"this release, a dialog in conversation": {reply: NativeReply{ThreadID: thread, Waiting: "an open dialog"}, want: "an open dialog"},
	} {
		tc.reply.Op, tc.reply.State = NativeStatus, NativeActive
		got, err := NativeDialog(t.Context(), func(context.Context, NativeOp) ([]byte, error) {
			return json.Marshal(tc.reply)
		}, !tc.task, cmp.Or(tc.kind, NativeClaude))
		if !errors.Is(err, tc.err) || err == nil && tc.err != nil || got != tc.want || got != "" && NativeWaiting(got) != got {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
}
