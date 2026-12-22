package workspace

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

const fixtureStagedNote = "staged"

const testLimit = int64(8 << 20)

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	cmd.Env = append(append(os.Environ(), testutil.GitQuietEnv()...), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func writeFixture(t *testing.T, root, name string, b []byte, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// fixtureTemplate is the repository newFixture copies. Building it takes many
// Git calls, so it is built once per test binary.
var fixtureTemplate struct {
	once  sync.Once
	built bool
	root  string
}

func TestMain(m *testing.M) {
	code := m.Run()
	if fixtureTemplate.root != "" {
		_ = os.RemoveAll(fixtureTemplate.root)
	}
	os.Exit(code)
}

// newFixture returns a private copy of a repository with committed, staged,
// unstaged, deleted, untracked and ignored changes. The copy keeps each
// file's exact mode; Git rehashes the copied files, so its state is the same.
func newFixture(t *testing.T) string {
	t.Helper()
	fixtureTemplate.once.Do(func() {
		parent, err := os.MkdirTemp("", "sproozi-workspace-fixture-")
		if err != nil {
			t.Fatal(err)
		}
		fixtureTemplate.root = parent
		root := filepath.Join(parent, "repository")
		if err = os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		buildFixture(t, root)
		fixtureTemplate.built = true
	})
	if !fixtureTemplate.built {
		t.Fatal("fixture repository failed to build in another test")
	}
	src := filepath.Join(fixtureTemplate.root, "repository")
	root := filepath.Join(testutil.PrivateDir(t), "repository")
	if err := os.CopyFS(root, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(src, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return os.Chmod(filepath.Join(root, rel), info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func buildFixture(t *testing.T, root string) {
	t.Helper()
	fixtureGit(t, root, "init", "--quiet", "--template=", "-b", "main")
	writeFixture(t, root, ".gitignore", []byte("ignored.dat\n"), 0644)
	writeFixture(t, root, "note.txt", []byte("original\n"), 0644)
	writeFixture(t, root, "binary.dat", []byte{0, 1, 0, 1}, 0644)
	writeFixture(t, root, "staged-delete.txt", []byte("delete in index\n"), 0644)
	writeFixture(t, root, "work-delete.txt", []byte("delete in worktree\n"), 0644)
	fixtureGit(t, root, "add", ".")
	fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "Initial fixture")
	fixtureGit(t, root, "branch", "other")
	fixtureGit(t, root, "tag", "v1")
	writeFixture(t, root, "note.txt", []byte("staged\n"), 0644)
	writeFixture(t, root, "binary.dat", []byte{0, 2, 0, 2}, 0644)
	writeFixture(t, root, "new.txt", []byte("staged new\n"), 0644)
	fixtureGit(t, root, "add", "note.txt", "binary.dat", "new.txt")
	fixtureGit(t, root, "rm", "--quiet", "staged-delete.txt")
	writeFixture(t, root, "note.txt", []byte("unstaged\n"), 0644)
	writeFixture(t, root, "binary.dat", []byte{0, 3, 0, 3}, 0644)
	writeFixture(t, root, "new.txt", []byte("unstaged new\n"), 0644)
	if err := os.Remove(filepath.Join(root, "work-delete.txt")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "loose/runner", []byte{0, 9, 8, 7}, 0755)
	writeFixture(t, root, "ignored.dat", []byte("private opt-in\n"), 0755)
}

func TestRestoreIncludesTheDestinationDefaultBranch(t *testing.T) {
	t.Parallel()
	probe := testutil.PrivateDir(t)
	fixtureGit(t, probe, "init", "--quiet", "--template=")
	branch := fixtureGit(t, probe, "symbolic-ref", "--short", "HEAD")
	source := newFixture(t)
	fixtureGit(t, source, "branch", "-m", branch)
	target := published(t, partsOf(t, prepared(t, source, Selection{})))
	if got := fixtureGit(t, target, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Fatalf("restored branch=%q want=%q", got, branch)
	}
	if got := fixtureGit(t, target, "show", ":note.txt"); got != fixtureStagedNote {
		t.Fatalf("restored index=%q want staged", got)
	}
	content, err := os.ReadFile(filepath.Join(target, "note.txt"))
	if err != nil || string(content) != "unstaged\n" {
		t.Fatalf("restored working file=%q: %v", content, err)
	}
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(root, p)
		if e != nil {
			return e
		}
		result[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func assertFile(t *testing.T, root, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", name, got, want)
	}
}

// Commands that an untrusted repository configures never run, and its configuration
// is not taken along.
func TestARepositorysCommandsNeverRun(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	marker := filepath.Join(testutil.PrivateDir(t), "unexpected-hook")
	for _, setting := range []string{"core.fsmonitor", "filter.hostile.clean", "filter.hostile.smudge"} {
		fixtureGit(t, root, "config", setting, "touch "+marker)
	}
	writeFixture(t, root, ".gitattributes", []byte("*.dat filter=hostile\n"), 0644)
	before := snapshot(t, root)
	parts := partsOf(t, prepared(t, root, Selection{}))
	if after := snapshot(t, root); !maps.Equal(after, before) {
		t.Error("the snapshot changed its source")
	}
	target := published(t, parts)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("repository command executed")
	}
	assertFile(t, target, "binary.dat", []byte{0, 3, 0, 3})
	config, err := os.ReadFile(filepath.Join(target, ".git", "config"))
	if err != nil || strings.Contains(string(config), "hostile") {
		t.Fatalf("source config exported: %v", err)
	}
}

func TestUnsupportedSourceFailsExplicitly(t *testing.T) {
	t.Parallel()
	t.Run("unborn", func(t *testing.T) {
		root := testutil.PrivateDir(t)
		fixtureGit(t, root, "init", "--quiet", "--template=")
		if _, err := capture(t, root); err == nil {
			t.Fatal("accepted unborn repository")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		root := newFixture(t)
		if err := os.Symlink("note.txt", filepath.Join(root, "link")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if _, err := capture(t, root); err == nil {
			t.Fatal("accepted symlink")
		}
	})
	t.Run("conflict", func(t *testing.T) {
		root := newFixture(t)
		blob := fixtureGit(t, root, "rev-parse", "HEAD:note.txt")
		cmd := exec.Command("git", "update-index", "--index-info")
		cmd.Dir = root
		cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", 40) + "\tnote.txt\n100644 " + blob + " 1\tnote.txt\n100644 " + blob + " 2\tnote.txt\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("conflict setup: %v %s", err, out)
		}
		if _, err := capture(t, root); err == nil {
			t.Fatal("accepted conflict")
		}
	})
	t.Run("submodule index", func(t *testing.T) {
		root := newFixture(t)
		head := fixtureGit(t, root, "rev-parse", "HEAD")
		fixtureGit(t, root, "update-index", "--add", "--cacheinfo", "160000,"+head+",module")
		if _, err := capture(t, root); err == nil {
			t.Fatal("accepted submodule index")
		}
	})
	t.Run("not a repository", func(t *testing.T) {
		if _, err := capture(t, testutil.PrivateDir(t)); !errors.Is(err, ErrNotRepository) {
			t.Fatalf("plain directory: %v", err)
		}
	})
}

func TestCaptureRejectsWindowsPathAliasesInGitTrees(t *testing.T) {
	for _, name := range []string{"CON.txt", "trailing.", "NOTE.TXT", "GIT~1/config"} {
		t.Run(name, func(t *testing.T) {
			root := newFixture(t)
			blob := fixtureGit(t, root, "rev-parse", "HEAD:note.txt")
			fixtureGit(t, root, "-c", "core.protectNTFS=false", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
			if _, err := capture(t, root); err == nil {
				t.Fatalf("accepted Windows path alias %q", name)
			}
		})
	}
}

// A selected ignored file that is missing, or not ignored, says which.
func TestIncludeIgnoredNamesAMissingOrTrackedFile(t *testing.T) {
	root := newFixture(t)
	if _, err := capture(t, root, "nothere"); err == nil ||
		!strings.Contains(err.Error(), "ignored file nothere does not exist in the repository") {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := capture(t, root, "note.txt"); err == nil ||
		!strings.Contains(err.Error(), "note.txt is not ignored by Git") {
		t.Fatalf("tracked file: %v", err)
	}
	// TestIgnoredSelectionBoundary covers every unsafe path.
	if _, err := capture(t, root, "../escape"); err == nil {
		t.Fatal("took a file from outside")
	}
}
