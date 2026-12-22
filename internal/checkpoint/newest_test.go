package checkpoint

import (
	"bytes"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// For an agent that ended without a word, the person's conversation that was written
// last is the one to open, and one that can't be read is named.
func TestCaptureFindsTheNewestConversation(t *testing.T) {
	t.Parallel()
	for _, kind := range chatHomes {
		for name, test := range map[string]struct {
			chats        []string
			opens, names string
		}{
			"none":    {},
			"damaged": {[]string{chatA}, "", chatA},
		} {
			t.Run(string(kind.kind)+"/"+name, func(t *testing.T) {
				t.Parallel()
				home := testutil.PrivateDir(t)
				for i, chat := range test.chats {
					put(t, home, kind.main(chat), "{}\n", chatDate.Add(-time.Duration(i)*time.Hour))
				}
				var out bytes.Buffer
				s, err := Capture(t.Context(), &out, Selection{Harness: kind.kind, Home: home, Workspace: testutil.PrivateDir(t), Newest: true}, checkpointLimit)
				if err != nil || s.ThreadID != test.opens || (s.Unopened == nil) != (test.names == "") || s.Unopened != nil && s.Unopened.Chat != test.names {
					t.Errorf("it opens %q, not %+v, %v", s.ThreadID, s.Unopened, err)
				}
			})
		}
	}
	// A subagent's is not the person's, however new.
	home, root := testutil.PrivateDir(t), testutil.PrivateDir(t)
	rows := func(chat, source string) string {
		return `{"type":"session_meta","payload":{"id":"` + chat + `","cli_version":"0.178.0","cwd":"` + root + `","source":` + source + `}}` + "\n" +
			`{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}` + "\n" +
			`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}` + "\n"
	}
	put(t, home, codexChat(chatA), rows(chatA, `"cli"`), chatDate)
	put(t, home, codexChat(chatB), rows(chatB, `"cli"`), chatDate.Add(time.Minute))
	put(t, home, codexChat(chatC), rows(chatC, `{"subagent":"review"}`), chatDate.Add(time.Hour))
	s, err := Capture(t.Context(), &bytes.Buffer{}, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA, Newest: true}, checkpointLimit)
	if err != nil || s.ThreadID != chatB {
		t.Errorf("it opens %q, not %+v, %v", s.ThreadID, s.Unopened, err)
	}
}
