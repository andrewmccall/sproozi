package workspace

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// trackedIgnoredRepo commits dist/app.js, which its .gitignore matches.
func trackedIgnoredRepo(t *testing.T) string {
	t.Helper()
	root := filepath.Join(testutil.PrivateDir(t), "r")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "init", "--quiet", "--template=", "-b", "main")
	writeFixture(t, root, ".gitignore", []byte("dist/\n"), 0o644)
	writeFixture(t, root, "dist/app.js", []byte("built\n"), 0o644)
	writeFixture(t, root, "a.txt", []byte("a\n"), 0o644)
	fixtureGit(t, root, "add", "-f", ".gitignore", "dist/app.js", "a.txt")
	fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "x")
	return root
}

func fileNames(s *Snapshot) []string {
	var n []string
	for _, f := range s.manifest.Files {
		n = append(n, f.Path)
	}
	return n
}

// A file Git tracks although .gitignore matches it is kept when the history can't be,
// and stays tracked once restored, so that the next save keeps it too: never left out
// unnamed.
func TestATrackedIgnoredFileOutlivesALostHistory(t *testing.T) {
	t.Parallel()
	random := make([]byte, 3<<20)
	_, _ = rand.Read(random)
	for name, take := range map[string]func(t *testing.T, root string) Selection{
		"history unreadable": func(*testing.T, string) Selection {
			return Selection{Stopped: true, WithoutHistory: reasonTooLong}
		},
		"history dropped for room": func(t *testing.T, root string) Selection {
			writeFixture(t, root, "hist.bin", random, 0o644)
			fixtureGit(t, root, "add", "hist.bin")
			fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "h")
			if err := os.Remove(filepath.Join(root, "hist.bin")); err != nil {
				t.Fatal(err)
			}
			return Selection{Stopped: true, Spare: []int64{testLimit - 2<<20}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := trackedIgnoredRepo(t)
			s := prepared(t, root, take(t, root))
			if s.lost == "" || !slices.Contains(fileNames(s), "dist/app.js") {
				t.Fatalf("saved without history (%q): %v, left out %+v", s.lost, fileNames(s), s.Omitted())
			}
			restored := published(t, partsOf(t, s))
			again := prepared(t, restored, Selection{Stopped: true})
			if !slices.Contains(fileNames(again), "dist/app.js") {
				t.Fatalf("the next save of the restored workspace: %v, left out %+v", fileNames(again), again.Omitted())
			}
		})
	}
}

// Once the history is left out, no reason still says that the history keeps something.
func TestNoReasonCountsOnAHistoryLeftOut(t *testing.T) {
	t.Parallel()
	root := trackedIgnoredRepo(t)
	if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	random := make([]byte, 3<<20)
	_, _ = rand.Read(random)
	writeFixture(t, root, "hist.bin", random, 0o644)
	fixtureGit(t, root, "add", "hist.bin", "link")
	fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "h")
	if err := os.Remove(filepath.Join(root, "hist.bin")); err != nil {
		t.Fatal(err)
	}
	s := prepared(t, root, Selection{Stopped: true, Spare: []int64{testLimit - 2<<20}})
	if s.lost == "" {
		t.Fatalf("the history was kept: %+v", s.Omitted())
	}
	for _, o := range s.Omitted().Listed {
		if o.Reason == reasonLinkKept || o.Reason == reasonUnfinished {
			t.Fatalf("%s: %q, with the history left out", o.Path, o.Reason)
		}
	}
}

// A workspace with no repository names its history once, and no index that isn't there.
func TestNoIndexIsNamedWithoutARepository(t *testing.T) {
	t.Parallel()
	root := testutil.PrivateDir(t)
	writeFixture(t, root, "a.txt", []byte("a\n"), 0o644)
	s := prepared(t, root, Selection{Stopped: true})
	if o := s.Omitted(); o.Count != 1 || o.Listed[0].Path != gitDir {
		t.Fatalf("left out %+v", o)
	}
}

// trackedAfterLostHistory saves root without its history, restores it, and gives the
// files the restored index tracks.
func trackedAfterLostHistory(t *testing.T, root string, change func([]part) []part) []string {
	t.Helper()
	parts := change(partsOf(t, prepared(t, root, Selection{Stopped: true, WithoutHistory: reasonTooLong})))
	return strings.Split(strings.TrimSpace(fixtureGit(t, published(t, parts), "ls-files", "--cached")), "\n")
}

// A tracked file is added back by its own name: one with a glob character in it doesn't
// also add the files that the glob would match.
func TestATrackedNameIsNoPattern(t *testing.T) {
	t.Parallel()
	root := trackedIgnoredRepo(t)
	writeFixture(t, root, "a[bc]", []byte("tracked\n"), 0o644)
	fixtureGit(t, root, "add", "a[bc]")
	fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "glob")
	writeFixture(t, root, "ab", []byte("untracked\n"), 0o644)
	got := trackedAfterLostHistory(t, root, func(p []part) []part { return p })
	if !slices.Contains(got, "a[bc]") || slices.Contains(got, "ab") {
		t.Fatalf("the restored index tracks %q", got)
	}
}

// On a disk where names that differ only in case are one, a tracked file restored
// under caseSuffix is tracked under that name, not under its twin's.
func TestATrackedCaseTwinIsTrackedWhereItWasRestored(t *testing.T) {
	t.Parallel()
	probe := testutil.PrivateDir(t)
	writeFixture(t, probe, "X", nil, 0o600)
	if _, err := os.Lstat(filepath.Join(probe, "x")); err != nil {
		t.Skip("names that differ in case are two on this disk")
	}
	root := trackedIgnoredRepo(t)
	if err := os.Rename(filepath.Join(root, "dist"), filepath.Join(root, "xist")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "Dist", []byte("twin\n"), 0o644)
	fixtureGit(t, root, "add", "-A", "--force")
	fixtureGit(t, root, "rm", "--cached", "--quiet", "Dist")
	// The twin Dist and the tracked xist/app.js, saved as dist/app.js: both can't be
	// on this disk at once.
	got := trackedAfterLostHistory(t, root, func(parts []part) []part {
		for i := range parts {
			parts[i].body = bytes.ReplaceAll(parts[i].body, []byte(`"xist/app.js"`), []byte(`"dist/app.js"`))
		}
		return parts
	})
	if !slices.Contains(got, "dist.case2/app.js") || slices.Contains(got, "dist/app.js") {
		t.Fatalf("the restored index tracks %q", got)
	}
}
