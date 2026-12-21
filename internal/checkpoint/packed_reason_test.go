package checkpoint

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A chat left out of a save whose room the file's bound narrowed is named for that
// bound only when the volume would have held it; a chat the volume can't hold is named
// for the volume.
func TestAChatLeftOutIsNamedForTheBoundItPassed(t *testing.T) {
	t.Parallel()
	home := testutil.PrivateDir(t)
	dir := "projects/-workspace-session-workspace/"
	files := smallWorkspace(t)
	room := files.Needs() + 64<<10
	volume := room + 1<<20
	put(t, home, dir+chatA+".jsonl", "{\"type\":\"user\"}\n", chatDate)
	put(t, home, dir+chatB+".jsonl", "{\"type\":\"user\",\"x\":\""+strings.Repeat("b", 256<<10)+"\"}\n", chatDate)
	put(t, home, dir+chatC+".jsonl", "{\"type\":\"user\",\"x\":\""+strings.Repeat("c", 2<<20)+"\"}\n", chatDate)
	var out bytes.Buffer
	s, err := Write(t.Context(), &out, Contents{Harness: harness.NativeClaude, Workspace: files, Home: home,
		Open: Open{ThreadID: chatA}, packed: true, volume: volume}, room)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{chatB: leftPacked, chatC: leftTooLarge}
	for _, f := range s.LeftOut.Listed {
		if want[f.Chat] != "" && f.Reason != want[f.Chat] {
			t.Errorf("%s: %q, want %q", f.Chat, f.Reason, want[f.Chat])
		}
		delete(want, f.Chat)
	}
	if len(want) != 0 {
		t.Fatalf("not named: %v in %+v", want, s.LeftOut)
	}
}
