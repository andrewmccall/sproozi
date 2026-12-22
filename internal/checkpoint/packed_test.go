package checkpoint

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// longChat is a Codex chat of about size bytes, whose rows are text that packs well,
// or one row of data that packs no smaller, as a picture does.
func longChat(t *testing.T, home, root, chat string, size int, blob bool) {
	t.Helper()
	var rows strings.Builder
	rows.WriteString(`{"type":"session_meta","payload":{"id":"` + chat + `","cli_version":"0.178.0","cwd":"` + root +
		`","source":"cli"}}` + "\n" + `{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}` + "\n")
	if blob {
		data := make([]byte, size*3/4)
		_, _ = rand.Read(data)
		rows.WriteString(`{"type":"event_msg","payload":{"type":"image","data":"` + base64.StdEncoding.EncodeToString(data) + `"}}` + "\n")
	}
	for i := 0; rows.Len() < size; i++ {
		rows.WriteString(`{"type":"event_msg","payload":{"type":"agent_message","message":"step ` + strings.Repeat("of a long chat ", 1+i%7) + `"}}` + "\n")
	}
	rows.WriteString(`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}` + "\n")
	put(t, home, codexChat(chat), rows.String(), chatDate)
}

// Chats that hold more than the saved file may are all saved when they pack into it:
// a save has the volume's room, and only its file has the checkpoint limit.
func TestLongChatsThatPackIntoTheFileAreSaved(t *testing.T) {
	t.Parallel()
	const chatSize, packed = 12 << 20, 16 << 20
	home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
	put(t, root, "note.txt", "kept", chatDate)
	for _, chat := range []string{chatA, chatB, chatC} {
		longChat(t, home, root, chat, chatSize, false)
	}
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA,
		Packed: packed}, 256<<20)
	if err != nil || s.LeftOut != nil || s.ThreadID != chatA || s.Room < 3*chatSize {
		t.Fatalf("saved %d of %+v, %v", s.Room, s.LeftOut, err)
	}
	if out.Len() > packed {
		t.Fatalf("the saved file holds %d bytes, over its bound", out.Len())
	}
	meta, err := Inspect(out.Bytes(), MaxRoom)
	if err != nil || meta.Unpacked != s.Room || meta.Bytes != out.Len() {
		t.Fatalf("read back %+v, %v", meta, err)
	}
}

// What packs no smaller, as a picture, is left out when the file has no room for it,
// in the plan's order, and named for the file's bound; the rest is saved.
func TestWhatPacksPastTheFileIsLeftOutAndNamed(t *testing.T) {
	t.Parallel()
	const packed = 4 << 20
	home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
	put(t, root, "note.txt", "kept", chatDate)
	longChat(t, home, root, chatA, 1<<20, false)
	longChat(t, home, root, chatB, 6<<20, true)
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA,
		Packed: packed}, 64<<20)
	if err != nil || s.ThreadID != chatA || !bytes.Contains(unpacked(t, out.Bytes()), []byte("kept")) {
		t.Fatalf("saved %+v %+v %+v, %v", s.Unopened, s.Omitted, s.LeftOut, err)
	}
	if out.Len() > packed {
		t.Fatalf("the saved file holds %d bytes, over its bound", out.Len())
	}
	if s.LeftOut == nil || s.LeftOut.Count != 1 || s.LeftOut.Listed[0].Chat != chatB || s.LeftOut.Listed[0].Reason != leftPacked {
		t.Fatalf("left out %+v", s.LeftOut)
	}
}

// A working file and Git's history that pack no smaller are left out for the file's
// bound, and named for it, as a chat is.
func TestWorkspaceDataThatPacksPastTheFileIsNamedForIt(t *testing.T) {
	t.Parallel()
	const packed = 4 << 20
	home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
	data := make([]byte, 6<<20)
	_, _ = rand.Read(data)
	put(t, root, "blob.bin", string(data), chatDate)
	put(t, root, "note.txt", "kept", chatDate)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-qm", "one"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(append(os.Environ(), testutil.GitQuietEnv()...), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=a",
			"GIT_AUTHOR_EMAIL=a@invalid", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put(t, root, "blob.bin", string(data[:len(data)-1]), chatDate)
	longChat(t, home, root, chatA, 1<<20, false)
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA,
		Packed: packed}, 64<<20)
	if err != nil || s.ThreadID != chatA || s.LeftOut != nil || !bytes.Contains(unpacked(t, out.Bytes()), []byte("kept")) {
		t.Fatalf("saved %+v %+v, %v", s.Omitted, s.LeftOut, err)
	}
	if out.Len() > packed || s.Omitted == nil {
		t.Fatalf("a file of %d bytes left out %+v", out.Len(), s.Omitted)
	}
	for _, o := range s.Omitted.Listed {
		if (o.Path == ".git" || o.Path == "blob.bin") && !strings.Contains(o.Reason, "maxCheckpointBytes") {
			t.Errorf("%s is named for %q", o.Path, o.Reason)
		}
	}
}
