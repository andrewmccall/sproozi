package workspace

import (
	"bytes"
	"encoding/hex"
	"os/exec"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A received workspace whose index holds a path that Git refuses when it restores the
// index is refused before anything is restored: a name Git takes for its own folder,
// on any platform, a link named for submodules, and a tree that Git wouldn't write.
// With the Git of this release, fsck --strict refuses each of these already, so the
// read-tree --dry-run beside it changes no outcome here. It stays as defence in depth:
// it asks the same Git that will restore the index, whose checks can differ by version.
func TestAReceivedWorkspaceWithAPathGitRefusesIsRefused(t *testing.T) {
	t.Parallel()
	repo := testutil.PrivateDir(t)
	git := func(input []byte, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git(nil, "init", "-q", ".")
	blob := git([]byte("x"), "hash-object", "-w", "--stdin")
	id, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(mode, name string) string { return mode + " " + name + "\x00" + string(id) }
	g := gitRunner{home: testutil.PrivateDir(t), limit: 1 << 20}
	for name, tree := range map[string]string{
		"git's own folder":    entry("100644", ".git"),
		"in other letters":    entry("100644", ".GIT"),
		"a short name for it": entry("100644", "git~1"),
		"with a trailing dot": entry("100644", ".git."),
		"a link for modules":  entry("120000", ".gitmodules"),
		"the same name twice": entry("100644", "a") + entry("100644", "a"),
		"out of order":        entry("100644", "b") + entry("100644", "a"),
	} {
		index := git([]byte(tree), "hash-object", "-t", "tree", "-w", "--stdin", "--literally")
		m := stored{Head: index, Index: index}
		if _, err := checkRepository(t.Context(), g, repo, m, []byte(index+"\n"), 1<<20, false); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
