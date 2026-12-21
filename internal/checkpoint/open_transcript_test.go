package checkpoint

import (
	"bytes"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// The open chat is kept only when its transcript is. A save that holds other files of
// it, such as a tool result, but not the transcript names it as not opened, and a
// resume begins a new chat instead of opening one with no messages.
func TestTheOpenChatIsKeptOnlyWithItsTranscript(t *testing.T) {
	t.Parallel()
	home := testutil.PrivateDir(t)
	dir := "projects/-workspace-session-workspace/"
	put(t, home, dir+chatA+".jsonl", "{\"type\":\"user\"}\n", chatDate)
	put(t, home, dir+chatA+"/tool-results/x.txt", "x", chatDate)
	var out bytes.Buffer
	s, err := Write(t.Context(), &out, Contents{Harness: harness.NativeClaude, Workspace: smallWorkspace(t), Home: home,
		Open: Open{ThreadID: chatA}, Skip: []string{dir + chatA + ".jsonl"}}, checkpointLimit)
	if err != nil {
		t.Fatal(err)
	}
	if s.ThreadID != "" || s.Unopened == nil || s.Unopened.Chat != chatA || s.Unopened.Path != dir+chatA+".jsonl" {
		t.Fatalf("a save without the open chat's transcript: thread %q, not opened %+v", s.ThreadID, s.Unopened)
	}
	if _, err := Inspect(out.Bytes(), checkpointLimit); err != nil {
		t.Fatalf("inspect: %v", err)
	}
}
