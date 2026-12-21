package harness

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Every harness reads its chats through openOwn: a file the agent closed to its own
// user is read, and keeps its mode.
func TestAChatFileTheAgentClosedIsRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	t.Parallel()
	name := filepath.Join(testutil.PrivateDir(t), "chat.jsonl")
	if err := os.WriteFile(name, []byte("row\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, 0); err != nil {
		t.Fatal(err)
	}
	file, err := openOwn(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if data, err := io.ReadAll(file); err != nil || string(data) != "row\n" {
		t.Errorf("read %q, %v", data, err)
	}
	if info, err := os.Lstat(name); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("left as %v, %v", info.Mode(), err)
	}
}
