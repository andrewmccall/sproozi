//go:build !windows

package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
	"golang.org/x/sys/unix"
)

// A stop's capture leaves out each working-tree entry Capture refuses for
// its own content, lists it with why, and restores everything else; Capture
// itself still fails on each.
func TestCaptureStoppedLeavesOutRefusedEntries(t *testing.T) {
	root := newFixture(t)
	outside := filepath.Join(testutil.PrivateDir(t), "secret")
	writeFixture(t, filepath.Dir(outside), "secret", []byte("outside the root\n"), 0600)
	for name, target := range map[string]string{"leak": outside, "link": "note.txt"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	// Git never lists a pipe, so neither capture meets it.
	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	// A tracked file replaced by a link, and one below a directory the agent
	// turned into a repository of its own.
	writeFixture(t, root, "tracked/inner.txt", []byte("tracked\n"), 0644)
	fixtureGit(t, root, "add", "tracked/inner.txt")
	if err := os.Remove(filepath.Join(root, "binary.dat")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("note.txt", filepath.Join(root, "binary.dat")); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, filepath.Join(root, "tracked"), "init", "--quiet", "--template=")
	clone := filepath.Join(root, "vendor-src")
	writeFixture(t, clone, "a.txt", []byte("a\n"), 0644)
	fixtureGit(t, clone, "init", "--quiet", "--template=")
	fixtureGit(t, clone, "add", ".")
	fixtureGit(t, clone, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "x")
	writeFixture(t, root, "aux.txt", []byte("a Windows device name\n"), 0644)
	writeFixture(t, root, "kept.txt", []byte("kept\n"), 0644)

	if _, err := Capture(t.Context(), root, nil, testLimit); err == nil {
		t.Fatal("Capture accepted the workspace")
	}
	data, err := CaptureStopped(t.Context(), root, []string{"ignored.dat", "gone.dat"}, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	omitted, err := Omitted(data, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	want := Omissions{Count: 7, Listed: []Omission{
		{"aux.txt", reasonName},
		{"binary.dat", reasonLink},
		{"gone.dat", reasonSelection},
		{"leak", reasonLink},
		{"link", reasonLink},
		{"tracked/inner.txt", reasonInNested},
		{"vendor-src", reasonNested},
	}}
	if !reflect.DeepEqual(omitted, want) {
		t.Fatalf("omitted\n%+v\nwant\n%+v", omitted, want)
	}
	restored := restoredFiles(t, data)
	assertFile(t, restored, "kept.txt", []byte("kept\n"))
	assertFile(t, restored, "ignored.dat", []byte("private opt-in\n"))
	for _, name := range []string{"aux.txt", "binary.dat", "leak", "link", "pipe", "tracked/inner.txt", "vendor-src"} {
		assertAbsent(t, restored, name)
	}
	// The left-out tracked files stay in the index, deleted from the working
	// tree, as Git shows a deletion.
	if got := fixtureGit(t, restored, "status", "--porcelain", "--", "binary.dat", "tracked"); got !=
		"MD binary.dat\nAD tracked/inner.txt" {
		t.Fatalf("restored status %q", got)
	}
}

// The list is bounded: the first entries by path, each cut to a bound, and
// a count of all of them.
func TestCaptureStoppedBoundsItsList(t *testing.T) {
	root := newFixture(t)
	long := strings.Repeat("l", 250)
	for i := range maxOmittedListed + 5 {
		if err := os.Symlink("note.txt", filepath.Join(root, fmt.Sprintf("%s%02d", long, i))); err != nil {
			t.Fatal(err)
		}
	}
	data, err := CaptureStopped(t.Context(), root, nil, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	omitted, err := Omitted(data, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	if omitted.Count != maxOmittedListed+5 || len(omitted.Listed) != maxOmittedListed {
		t.Fatalf("count %d, listed %d", omitted.Count, len(omitted.Listed))
	}
	if p := omitted.Listed[0].Path; len(p) != maxOmittedPathBytes || !strings.HasSuffix(p, omittedPathCut) {
		t.Fatalf("listed path %q", p)
	}
}

// What is wrong with the whole capture still fails a stop's capture: a byte
// limit, and a link in the index, which is Git's history rather than an entry
// it can leave out.
func TestCaptureStoppedStillFailsTheWholeCapture(t *testing.T) {
	if _, err := CaptureStopped(t.Context(), newFixture(t), nil, 512); !errors.Is(err, ErrByteLimit) {
		t.Fatalf("byte limit: %v", err)
	}
	root := newFixture(t)
	if err := os.Symlink("note.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "add", "link")
	if _, err := CaptureStopped(t.Context(), root, nil, testLimit); err == nil {
		t.Fatal("accepted a link in the index")
	}
}

// Restore refuses a list over capture's bounds, as it is untrusted input.
func TestRestoreRefusesAnUnboundedList(t *testing.T) {
	for name, o := range map[string]*Omissions{
		"no entries":        {Count: 0},
		"more than counted": {Count: 1, Listed: []Omission{{"a", "r"}, {"b", "r"}}},
		"path too long":     {Count: 1, Listed: []Omission{{strings.Repeat("p", maxOmittedPathBytes+1), "r"}}},
		"empty reason":      {Count: 1, Listed: []Omission{{"a", ""}}},
	} {
		if validOmissions(o) {
			t.Errorf("%s: accepted", name)
		}
	}
	if !validOmissions(nil) || !validOmissions(&Omissions{Count: maxEntries}) {
		t.Fatal("refused a list within its bounds")
	}
}
