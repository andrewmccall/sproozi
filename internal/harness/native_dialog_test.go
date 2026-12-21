package harness

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// A stop that can't save the session is refused before it begins: one in an agent
// image before 0.4.0 that has no conversation yet, or whose supervisor lost Claude's
// chat to /clear, which nothing can end. A task has none to keep.
func TestNativeDialogRefusesAStopThatCouldSaveNothing(t *testing.T) {
	const thread = "01a126e8-288d-7350-9b52-627e16048343"
	saves := &NativeCompletion{Observation: NativeSavesAlways}
	for name, tc := range map[string]struct {
		reply NativeReply
		task  bool
		want  string
		err   error
	}{
		"earlier image, after /clear": {reply: NativeReply{Completion: &NativeCompletion{Rejected: olderImageCleared}},
			err: ErrOlderImageChat},
		"earlier image, no conversation":         {reply: NativeReply{}, want: nativeFirstTurn},
		"earlier image, a conversation":          {reply: NativeReply{ThreadID: thread}},
		"earlier image, a task":                  {reply: NativeReply{}, task: true},
		"this release, no conversation":          {reply: NativeReply{Completion: saves}},
		"this release, a dialog and no thread":   {reply: NativeReply{Completion: saves, Waiting: "an open dialog"}, want: "an open dialog"},
		"this release, a dialog in conversation": {reply: NativeReply{ThreadID: thread, Waiting: "an open dialog"}, want: "an open dialog"},
	} {
		tc.reply.Op, tc.reply.State = NativeStatus, NativeActive
		got, err := NativeDialog(t.Context(), func(context.Context, NativeOp) ([]byte, error) {
			return json.Marshal(tc.reply)
		}, !tc.task)
		if !errors.Is(err, tc.err) || err == nil && tc.err != nil || got != tc.want || got != "" && NativeWaiting(got) != got {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
}
