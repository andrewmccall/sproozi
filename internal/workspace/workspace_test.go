package workspace

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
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
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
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
	data, err := Capture(t.Context(), source, nil, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(testutil.PrivateDir(t), "restored")
	if err = Restore(t.Context(), data, target, testLimit); err != nil {
		t.Fatal(err)
	}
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
func TestRoundTripPreservesGitAndUnfinishedState(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	head := fixtureGit(t, root, "rev-parse", "HEAD")
	// Commands configured by an untrusted repository must never run at capture.
	marker := filepath.Join(testutil.PrivateDir(t), "unexpected-hook")
	fixtureGit(t, root, "config", "core.fsmonitor", "touch "+marker)
	fixtureGit(t, root, "config", "filter.hostile.clean", "touch "+marker)
	fixtureGit(t, root, "config", "filter.hostile.smudge", "touch "+marker)
	writeFixture(t, root, ".gitattributes", []byte("*.dat filter=hostile\n"), 0644)
	before := snapshot(t, root)
	data, err := Capture(context.Background(), root, nil, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	after := snapshot(t, root)
	if len(after) != len(before) {
		t.Fatal("capture changed source files")
	}
	for p, want := range before {
		if after[p] != want {
			t.Errorf("capture changed source %s", p)
		}
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("repository command executed")
	}
	dst := filepath.Join(testutil.PrivateDir(t), "restored")
	if err = Restore(context.Background(), data, dst, testLimit); err != nil {
		t.Fatal(err)
	}
	if got := fixtureGit(t, dst, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD changed: %s", got)
	}
	if got := fixtureGit(t, dst, "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Errorf("branch: %s", got)
	}
	if got := fixtureGit(t, dst, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main\nrefs/heads/other\nrefs/tags/v1" {
		t.Errorf("refs: %s", got)
	}
	if got := fixtureGit(t, dst, "show", ":note.txt"); got != fixtureStagedNote {
		t.Errorf("index: %s", got)
	}
	if got := fixtureGit(t, dst, "show", ":new.txt"); got != "staged new" {
		t.Errorf("new index: %s", got)
	}
	cmd := exec.Command("git", "show", ":binary.dat")
	cmd.Dir = dst
	binary, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(binary, []byte{0, 2, 0, 2}) {
		t.Errorf("binary index: %v", binary)
	}
	assertFile(t, dst, "note.txt", []byte("unstaged\n"))
	assertFile(t, dst, "binary.dat", []byte{0, 3, 0, 3})
	assertFile(t, dst, "new.txt", []byte("unstaged new\n"))
	assertFile(t, dst, "loose/runner", []byte{0, 9, 8, 7})
	for _, p := range []string{"staged-delete.txt", "work-delete.txt", "ignored.dat"} {
		if _, err = os.Stat(filepath.Join(dst, p)); !os.IsNotExist(err) {
			t.Errorf("unexpected restored %s", p)
		}
	}
	assertRestoredMode(t, filepath.Join(dst, "loose/runner"), 0755)
	if got := fixtureGit(t, dst, "status", "--porcelain=v1", "--untracked-files=all"); got != "MM binary.dat\nAM new.txt\nMM note.txt\nD  staged-delete.txt\n D work-delete.txt\n?? .gitattributes\n?? loose/runner" {
		t.Errorf("Git status: %q", got)
	}
	config, err := os.ReadFile(filepath.Join(dst, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "hostile") {
		t.Fatal("source config exported")
	}
	fixtureGit(t, dst, "fsck", "--full", "--strict")
}
func TestIgnoredSelectionAndDetachedHead(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	fixtureGit(t, root, "checkout", "--quiet", "--detach")
	data, err := Capture(context.Background(), root, []string{"ignored.dat"}, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(testutil.PrivateDir(t), "restored")
	if err = Restore(context.Background(), data, dst, testLimit); err != nil {
		t.Fatal(err)
	}
	assertFile(t, dst, "ignored.dat", []byte("private opt-in\n"))
	assertRestoredMode(t, filepath.Join(dst, "ignored.dat"), 0755)
	if head, err := os.ReadFile(filepath.Join(dst, ".git", "HEAD")); err != nil || strings.HasPrefix(string(head), "ref:") {
		t.Fatalf("not detached: %s %v", head, err)
	}
	// TestIgnoredSelectionBoundary covers every unsafe path. One here proves
	// that Capture applies that check.
	for _, p := range []string{"../escape", "note.txt", "loose"} {
		if _, err = Capture(context.Background(), root, []string{p}, testLimit); err == nil {
			t.Errorf("accepted ignored selection %q", p)
		}
	}
}
func TestInvalidArchiveNeverPublishesDestination(t *testing.T) {
	t.Parallel()
	data, err := Capture(context.Background(), newFixture(t), nil, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	m, bundle, files, err := decode(data, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*manifest, *[]byte, *[][]byte){
		"traversal":    func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Path = "../escape" },
		"absolute":     func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Path = "/tmp/escape" },
		"control":      func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Path = "nested/.git/config" },
		"reserved":     func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Path = "CON.txt" },
		"trailing dot": func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Path = "invalid." },
		"digest":       func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Digest = strings.Repeat("0", 64) },
		"special mode": func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[0].Mode = 04755 },
		"git payload": func(m *manifest, b *[]byte, _ *[][]byte) {
			*b = []byte("not a Git bundle")
			m.Bundle = descriptor("repository.bundle", *b, 0600)
		},
		"duplicate path":           func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[1].Path = m.Files[0].Path },
		"case alias":               func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[1].Path = strings.ToUpper(m.Files[0].Path) },
		"file directory collision": func(m *manifest, _ *[]byte, _ *[][]byte) { m.Files[1].Path = m.Files[0].Path + "/child" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			copyM := m
			copyM.Files = append([]entry(nil), m.Files...)
			copyBundle := append([]byte(nil), bundle...)
			copyFiles := append([][]byte(nil), files...)
			mutate(&copyM, &copyBundle, &copyFiles)
			bad, err := encode(copyM, copyBundle, copyFiles, testLimit)
			if err != nil {
				t.Fatal(err)
			}
			parent := testutil.PrivateDir(t)
			dst := filepath.Join(parent, "target")
			writeFixture(t, parent, "sentinel", []byte("unchanged"), 0600)
			if err = Restore(context.Background(), bad, dst, testLimit); err == nil {
				t.Fatal("accepted invalid archive")
			}
			assertFile(t, parent, "sentinel", []byte("unchanged"))
			if _, err = os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatal("destination created on failure")
			}
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Fatal("staging left behind")
			}
		})
	}
	dst := filepath.Join(testutil.PrivateDir(t), "target")
	if err = Restore(context.Background(), data, dst, int64(len(data)-1)); err == nil {
		t.Fatal("accepted oversized archive")
	}
	if _, err = os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatal("oversize published target")
	}
	existing := testutil.PrivateDir(t)
	writeFixture(t, existing, "sentinel", []byte("original"), 0600)
	if err = Restore(context.Background(), data, existing, testLimit); err == nil {
		t.Fatal("overwrote existing destination")
	}
	assertFile(t, existing, "sentinel", []byte("original"))
}
func TestUnsupportedSourceFailsExplicitly(t *testing.T) {
	t.Parallel()
	t.Run("unborn", func(t *testing.T) {
		root := testutil.PrivateDir(t)
		fixtureGit(t, root, "init", "--quiet", "--template=")
		if _, err := Capture(context.Background(), root, nil, testLimit); err == nil {
			t.Fatal("accepted unborn repository")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		root := newFixture(t)
		if err := os.Symlink("note.txt", filepath.Join(root, "link")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if _, err := Capture(context.Background(), root, nil, testLimit); err == nil {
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
		if _, err := Capture(context.Background(), root, nil, testLimit); err == nil {
			t.Fatal("accepted conflict")
		}
	})
	t.Run("submodule index", func(t *testing.T) {
		root := newFixture(t)
		head := fixtureGit(t, root, "rev-parse", "HEAD")
		fixtureGit(t, root, "update-index", "--add", "--cacheinfo", "160000,"+head+",module")
		if _, err := Capture(context.Background(), root, nil, testLimit); err == nil {
			t.Fatal("accepted submodule index")
		}
	})
	t.Run("byte limit", func(t *testing.T) {
		if _, err := Capture(context.Background(), newFixture(t), nil, 512); !errors.Is(err, ErrByteLimit) {
			t.Fatalf("undersized byte limit: %v", err)
		}
	})
	t.Run("expanded objects report their size", func(t *testing.T) {
		root := newFixture(t)
		// Zeros compress well, so the packed files fit and only the expanded
		// objects exceed the limit.
		if err := os.WriteFile(filepath.Join(root, "zeros"), make([]byte, 1<<20), 0600); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, root, "add", "zeros")
		fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "-q", "-m", "zeros")
		fixtureGit(t, root, "rm", "-q", "zeros")
		fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "-q", "-m", "remove")
		fixtureGit(t, root, "gc", "-q")
		_, err := Capture(context.Background(), root, nil, 512<<10)
		if !errors.Is(err, ErrByteLimit) || !strings.Contains(err.Error(), "expanded Git objects total 1.0 MiB") {
			t.Fatalf("expanded objects: %v", err)
		}
	})
	t.Run("not a repository", func(t *testing.T) {
		if _, err := Capture(context.Background(), testutil.PrivateDir(t), nil, testLimit); !errors.Is(err, ErrNotRepository) {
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
			if _, err := Capture(t.Context(), root, nil, testLimit); err == nil {
				t.Fatalf("accepted Windows path alias %q", name)
			}
		})
	}
}

// A selected ignored file that is missing, or not ignored, says which.
func TestIncludeIgnoredNamesAMissingOrTrackedFile(t *testing.T) {
	root := newFixture(t)
	if _, err := Capture(t.Context(), root, []string{"nothere"}, testLimit); err == nil ||
		!strings.Contains(err.Error(), "ignored file nothere does not exist in the repository") {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := Capture(t.Context(), root, []string{"note.txt"}, testLimit); err == nil ||
		!strings.Contains(err.Error(), "note.txt is not ignored by Git") {
		t.Fatalf("tracked file: %v", err)
	}
}
