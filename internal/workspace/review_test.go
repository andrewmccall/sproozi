//go:build !windows

package workspace

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// The check before a stop names only what it knows a save would leave out. A history
// that takes longer than the check has is no such thing.
func TestTheCheckRefusesNothingForTime(t *testing.T) {
	root := newFixture(t)
	testutil.FakeGit(t, `case "$PWD $all" in */empty*) ;; *" fsck "*) sleep 6 </dev/null >/dev/null 2>&1;; esac`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := Prepare(ctx, root, Selection{Stopped: true, Beforehand: true}, testLimit)
	if err != nil {
		t.Skipf("no answer, which lets the stop go on: %v", err)
	}
	defer s.Close()
	if o := s.Omitted(); o.Count != 0 {
		t.Errorf("it would refuse the stop: %+v", o)
	}
}

// A history that took too long once is no proof that it can't be saved: nobody is in a
// hurry, so the next try saves it.
func TestAHistoryThatIsSlowOnceIsSavedTheNextTime(t *testing.T) {
	root := newFixture(t)
	once := filepath.Join(testutil.PrivateDir(t), "once")
	testutil.FakeGit(t, `case "$all" in *" fsck "*) if [ ! -e '`+once+`' ]; then : > '`+once+`'; sleep 3 </dev/null >/dev/null 2>&1; fi;; esac`)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	s, err := Prepare(ctx, root, Selection{Stopped: true}, testLimit)
	if err == nil {
		defer s.Close()
		t.Fatalf("the history was given up in the first try: %+v", s.Omitted())
	}
}

// Names are bytes to Git: two branches whose names differ in one byte that isn't UTF-8
// are both saved and both restored, as are a and a/b, which only packed-refs can hold.
func TestBranchesWithAnyNameAreRestored(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	head := fixtureGit(t, root, "rev-parse", "HEAD")
	names := []string{"refs/heads/caf\xe8", "refs/heads/caf\xe9", "refs/heads/a", "refs/heads/a/b", "refs/heads/" + strings.Repeat("p", 252)}
	packed := ""
	for _, name := range names {
		packed += head + " " + name + "\n"
	}
	file := filepath.Join(root, ".git", "packed-refs")
	old, _ := os.ReadFile(file)
	mustWrite(t, file, string(old)+packed)
	restored := published(t, partsOf(t, prepared(t, root, Selection{Stopped: true})))
	listed := fixtureGit(t, restored, "for-each-ref", "--format=%(refname)")
	for _, name := range names {
		if !strings.Contains(listed+"\n", name+"\n") {
			t.Errorf("%q is gone: %q", name, listed)
		}
	}
}

// Two file names that differ in one byte that isn't UTF-8 are two files.
func TestFilesWithAnyNameAreRestored(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	for _, name := range []string{"caf\xe8", "caf\xe9"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Skipf("this disk holds no such name: %v", err)
		}
	}
	restored := published(t, partsOf(t, prepared(t, root, Selection{Stopped: true})))
	for _, name := range []string{"caf\xe8", "caf\xe9"} {
		if data, err := os.ReadFile(filepath.Join(restored, name)); err != nil || string(data) != name {
			t.Errorf("%q: %q, %v", name, data, err)
		}
	}
}

// A file or directory that the agent closed to itself is saved, as the helper is its
// owner, and the save fails for none of them.
func TestFilesThatTheAgentClosedAreSaved(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	root := newFixture(t)
	writeFixture(t, root, "closed.txt", []byte("closed\n"), 0o000)
	writeFixture(t, root, "tracked/in.txt", []byte("tracked\n"), 0o600)
	fixtureGit(t, root, "add", "tracked/in.txt")
	writeFixture(t, root, "untracked/in.txt", []byte("untracked\n"), 0o600)
	// The sticky bit is given back too. What is under it is refused as special.
	writeFixture(t, root, "sticky/in.txt", []byte("sticky\n"), 0o600)
	closed := map[string]os.FileMode{"closed.txt": 0, "tracked": 0, "untracked": 0, "sticky": os.ModeSticky}
	for _, dir := range []string{"tracked", "untracked", "sticky"} {
		if err := os.Chmod(filepath.Join(root, dir), closed[dir]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, dir := range []string{"tracked", "untracked", "sticky"} {
			_ = os.Chmod(filepath.Join(root, dir), 0o700)
		}
	})
	s, err := Prepare(t.Context(), root, Selection{Stopped: true}, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	// The modes of the directories it opened are not kept, and the person is told.
	named := map[string]string{}
	for _, o := range s.Omitted().Listed {
		named[o.Path] = o.Reason
	}
	for _, dir := range []string{"tracked", "untracked"} {
		if !strings.Contains(named[dir], "not its mode, 000") {
			t.Errorf("%s: %q", dir, named[dir])
		}
	}
	restored := published(t, partsOf(t, s))
	// A stop that fails after this changes nothing in the session.
	s.Close()
	for name, mode := range closed {
		if info, err := os.Lstat(filepath.Join(root, name)); err != nil || OwnMode(info) != mode {
			t.Errorf("%s was left as %v, not %v: %v", name, info.Mode(), mode, err)
		}
	}
	for name, want := range map[string]string{"closed.txt": "closed\n", "tracked/in.txt": "tracked\n", "untracked/in.txt": "untracked\n"} {
		_ = os.Chmod(filepath.Join(restored, filepath.Dir(name)), 0o700)
		_ = os.Chmod(filepath.Join(restored, name), 0o600)
		if data, err := os.ReadFile(filepath.Join(restored, name)); err != nil || string(data) != want {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}
}

// The notice that Git's history can't be saved is never cut from the list.
func TestTheHistoryComesFirst(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	for i := range maxOmittedListed + 2 {
		fixtureGit(t, root, "worktree", "add", "--quiet", "--detach", filepath.Join(testutil.PrivateDir(t), "tree"+strings.Repeat("x", i)))
	}
	mustWrite(t, filepath.Join(root, ".git", "HEAD"), "damaged")
	if o := prepared(t, root, Selection{Stopped: true}).Omitted(); len(o.Listed) == 0 || o.Listed[0].Path != ".git" {
		t.Errorf("the history isn't named first: %+v", o)
	}
}

// What an agent committed is checked by our own rules before Git writes it out here.
func TestARevisionIsCheckedBeforeItIsWritten(t *testing.T) {
	root := newFixture(t)
	if err := os.Symlink("/", filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	fixtureGit(t, root, "add", "link")
	fixtureGit(t, root, "commit", "--quiet", "-m", "link")
	parts := partsOf(t, prepared(t, root, Selection{Stopped: true}))
	log := filepath.Join(testutil.PrivateDir(t), "log")
	testutil.FakeGit(t, `echo "$all" >> '`+log+`'`)
	_, err := PrepareRevision(t.Context(), sourceOf(parts), fixtureGit(t, root, "rev-parse", "HEAD"), testutil.PrivateDir(t), testLimit)
	ran, _ := os.ReadFile(log)
	if err == nil || strings.Contains(string(ran), " checkout ") {
		t.Errorf("checked out before it was refused: %v", err)
	}
}

// A large file stored as a difference from another is stored whole, as a restore would
// otherwise need both in memory.
func TestALargeDifferenceIsStoredWhole(t *testing.T) {
	root := newFixture(t)
	big := make([]byte, 3<<20)
	for i := range big {
		big[i] = byte(i * 7 % 251)
	}
	writeFixture(t, root, "big.dat", big, 0o600)
	fixtureGit(t, root, "add", "big.dat")
	fixtureGit(t, root, "commit", "--quiet", "-m", "big")
	big[100] ^= 1
	writeFixture(t, root, "big.dat", big, 0o600)
	fixtureGit(t, root, "commit", "--quiet", "-am", "bigger")
	fixtureGit(t, root, "-c", "core.bigFileThreshold=1g", "gc", "--quiet", "--aggressive")
	log := filepath.Join(testutil.PrivateDir(t), "log")
	testutil.FakeGit(t, `echo "$all" >> '`+log+`'`)
	partsOf(t, prepared(t, root, Selection{Stopped: true}))
	ran, _ := os.ReadFile(log)
	if !strings.Contains(string(ran), "--no-reuse-delta") {
		t.Error("the difference is kept")
	}
}

// Whether Git's failure is the repository's is decided without reading what it printed,
// which can be an agent's path.
func TestAGitFailureIsJudgedWithoutItsText(t *testing.T) {
	t.Parallel()
	err := exec.Command("sh", "-c", "echo 'error: Input/output error' >&2; exit 128").Run()
	if !refusesHistory(errors.Join(err, errors.New("index entry Input/output error"))) {
		t.Error("an agent's path decided it")
	}
}

// A rebase that set changes aside names them, as a save keeps nothing of them.
func TestARebaseNamesWhatItSetAside(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	if err := os.MkdirAll(filepath.Join(root, ".git", "rebase-merge"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".git", "rebase-merge", "autostash"), fixtureGit(t, root, "rev-parse", "HEAD"))
	o := prepared(t, root, Selection{Stopped: true}).Omitted()
	if !strings.Contains(strings.Join(func() []string {
		var all []string
		for _, e := range o.Listed {
			all = append(all, e.Path+": "+e.Reason)
		}
		return all
	}(), "\n"), "autostash") {
		t.Errorf("the changes set aside aren't named: %+v", o)
	}
}

// One committed file whose name isn't UTF-8 costs nothing of the history, and is restored.
func TestACommittedNameThatIsNotUTF8KeepsTheHistory(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	blob := fixtureGit(t, root, "rev-parse", "HEAD:note.txt")
	fixtureGit(t, root, "update-index", "--add", "--cacheinfo", "100644,"+blob+",caf\xe9")
	fixtureGit(t, root, "commit", "--quiet", "-m", "latin-1")
	s := prepared(t, root, Selection{Stopped: true})
	if o := s.Omitted(); o.Count != 0 && o.Listed[0].Path == ".git" {
		t.Errorf("the history was left out: %+v", o)
	}
	restored := published(t, partsOf(t, s))
	if fixtureGit(t, restored, "ls-tree", "--name-only", "-z", "HEAD") == "" {
		t.Error("nothing was restored")
	}
}

// Git that is killed reading HEAD says nothing about the branch: another try follows.
func TestGitKilledReadingHeadIsTriedAgain(t *testing.T) {
	root := newFixture(t)
	testutil.FakeGit(t, `case "$PWD $all" in */empty*) ;; *" rev-parse "*) kill -9 $$;; esac`)
	s, err := Prepare(t.Context(), root, Selection{Stopped: true}, testLimit)
	if err == nil {
		defer s.Close()
		t.Errorf("it gave up the history at once: %+v", s.Omitted())
	}
}

// An agent that removed the workspace's parent too is saved without files.
func TestAWorkspaceWhoseParentIsGoneIsSaved(t *testing.T) {
	t.Parallel()
	s := prepared(t, filepath.Join(testutil.PrivateDir(t), "gone", "workspace"), Selection{Stopped: true})
	published(t, partsOf(t, s))
}

// Work can't start from a revision with a submodule, and the error says so.
func TestARevisionWithASubmoduleIsNamed(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	fixtureGit(t, root, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",module")
	fixtureGit(t, root, "commit", "--quiet", "-m", "module")
	parts := partsOf(t, prepared(t, root, Selection{Stopped: true}))
	_, err := PrepareRevision(t.Context(), sourceOf(parts), fixtureGit(t, root, "rev-parse", "HEAD"), testutil.PrivateDir(t), testLimit)
	if err == nil || !strings.Contains(err.Error(), "submodule") {
		t.Errorf("got %v", err)
	}
}

// An error at any access to one path leaves out that path, named, and nothing else.
func TestAnErrorAboutOnePathIsANamedOmission(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"note.txt", "new.txt", "loose/runner"} {
		for _, op := range []string{opLstat, opOpen, opRead} {
			t.Run(path+" "+op, func(t *testing.T) {
				t.Parallel()
				root := newFixture(t)
				take := Selection{Stopped: true, fault: func(at, name string) error {
					if at == op && name == filepath.Join(root, filepath.FromSlash(path)) {
						return &fs.PathError{Op: op, Path: name, Err: syscall.EIO}
					}
					return nil
				}}
				s, err := Prepare(t.Context(), root, take, testLimit)
				if err != nil {
					t.Fatalf("the save failed: %v", err)
				}
				defer s.Close()
				if op == opRead {
					// Reading begins once the parts are written: the file is named, and
					// the next try, which the helper makes, leaves it out.
					var changed *Changed
					if err = s.WriteTo(t.Context(), func(_ string, _ int64, body io.Reader) error {
						_, err := io.Copy(io.Discard, body)
						return err
					}); !errors.As(err, &changed) || changed.Path != path {
						t.Fatalf("got %v, want %q named", err, path)
					}
					take.Skip = []string{path}
					if s, err = Prepare(t.Context(), root, take, testLimit); err != nil {
						t.Fatal(err)
					}
					defer s.Close()
				}
				o := s.Omitted()
				if o.Count != 1 || o.Listed[0].Path != path {
					t.Fatalf("left out %+v, want only %q", o, path)
				}
				restored := published(t, partsOf(t, s))
				if _, err = os.Stat(filepath.Join(restored, "binary.dat")); err != nil {
					t.Errorf("the rest wasn't restored: %v", err)
				}
			})
		}
	}
}

// What would fail on every try is left out on the first, with its true reason.
func TestWhatAlwaysFailsIsLeftOutAtOnce(t *testing.T) {
	for name, test := range map[string]struct {
		make   func(t *testing.T, root string)
		reason string
	}{
		"a sparse index": {func(t *testing.T, root string) {
			fixtureGit(t, root, "update-index", "--skip-worktree", "note.txt")
		}, "what was staged"},
		"the reserved reference": {func(t *testing.T, root string) {
			fixtureGit(t, root, "update-ref", indexRef, "HEAD")
		}, "reserved reference"},
		"a listing over its limit": {func(t *testing.T, _ string) {
			testutil.FakeGit(t, `case "$all" in *" --others "*) head -c 70000000 /dev/zero | tr '\0' a; exit 0;; esac`)
		}, "too many for Git to list"},
	} {
		t.Run(name, func(t *testing.T) {
			root := newFixture(t)
			test.make(t, root)
			s, err := Prepare(t.Context(), root, Selection{Stopped: true}, testLimit)
			if err != nil {
				t.Fatalf("the first try failed: %v", err)
			}
			defer s.Close()
			if o := s.Omitted(); o.Count == 0 || !strings.Contains(o.Listed[0].Reason, test.reason) {
				t.Errorf("left out %+v, want a reason with %q", o, test.reason)
			}
		})
	}
}

// versioned is root with a committed file of size in two versions that Git stores as a
// difference, and a third, uncommitted.
func versioned(t *testing.T, size int) string {
	t.Helper()
	root := newFixture(t)
	big := make([]byte, size)
	_, _ = rand.Read(big)
	stream := &strings.Builder{}
	for i, change := range []string{"one", "two"} {
		copy(big[1000:], change)
		fmt.Fprintf(stream, "blob\nmark :%d\ndata %d\n%s\n", i+1, len(big), big)
	}
	head := fixtureGit(t, root, "rev-parse", "HEAD")
	fmt.Fprintf(stream, "commit refs/heads/main\ncommitter a <a@invalid> 0 +0000\ndata 3\none\nfrom %s\nM 100644 :1 big\n\n", head)
	fmt.Fprintf(stream, "commit refs/heads/main\ncommitter a <a@invalid> 1 +0000\ndata 3\ntwo\nM 100644 :2 big\n\n")
	fastImport(t, root, stream.String())
	fixtureGit(t, root, "reset", "--quiet", "--hard", "main")
	copy(big[2000:], "uncommitted")
	mustWrite(t, filepath.Join(root, "big"), string(big))
	return root
}

func fastImport(t *testing.T, root, stream string) {
	t.Helper()
	cmd := exec.Command("git", "-c", "fastimport.unpackLimit=0", "fast-import", "--quiet", "--force")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(stream)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

// When room is short the history goes before an uncommitted file, and before another
// chat, but only when that lets the chat in.
func TestTheHistoryGoesFirstWhenRoomIsShort(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		size, files, limit, keep int64
		spare                    []int64
		history                  bool
	}{
		"room for all":                 {3 << 20, 0, 16 << 20, 0, nil, true},
		"room only for differences":    {3 << 20, 0, 8 << 20, 0, nil, false},
		"room for all but other chats": {3 << 20, 0, 16 << 20, 0, []int64{8 << 20}, false},
		"room for files and open chat": {3 << 20, 0, 10 << 20, 5 << 20, nil, false},
		"a chat that fits either way":  {3 << 20, 0, 16 << 20, 0, []int64{1 << 20, 64 << 20}, true},
		// The reviewer's example: the subagent's log is left out whatever is done.
		"a chat that never fits": {5 << 20, 100 << 20, 512 << 20, 0, []int64{600 << 20}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := versioned(t, int(test.size))
			if test.files > 0 {
				// Sparse: it takes its size on no disk.
				mustWrite(t, filepath.Join(root, "files"), "")
				if err := os.Truncate(filepath.Join(root, "files"), test.files); err != nil {
					t.Fatal(err)
				}
			}
			s, err := Prepare(t.Context(), root, Selection{Stopped: true, Keep: test.keep, Spare: test.spare}, test.limit)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if !slices.ContainsFunc(s.manifest.Files, func(f workingFile) bool { return f.Path == "big" }) {
				t.Fatalf("the uncommitted file was left out: %+v", s.Omitted())
			}
			o := s.Omitted()
			if lost := o.Count > 0 && o.Listed[0].Path == ".git"; lost == test.history {
				t.Errorf("history kept %v, want %v: %+v", !lost, test.history, o)
			}
			if !test.history && !strings.Contains(o.Listed[0].Reason, reasonNoRoom) {
				t.Errorf("the reason is %q", o.Listed[0].Reason)
			}
		})
	}
}

// A small file stored as a difference from a large one needs the large one whole on
// restore: it is saved whole.
func TestASmallDifferenceOnALargeBaseIsSavedWhole(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	big := make([]byte, 3<<20)
	_, _ = rand.Read(big)
	small := big[:512<<10]
	head := fixtureGit(t, root, "rev-parse", "HEAD")
	fastImport(t, root, fmt.Sprintf("blob\nmark :1\ndata %d\n%s\nblob\nmark :2\ndata %d\n%s\n", len(big), big, len(small), small)+
		fmt.Sprintf("commit refs/heads/main\ncommitter a <a@invalid> 0 +0000\ndata 3\none\nfrom %s\nM 100644 :1 big\nM 100644 :2 small\n\n", head)+
		"commit refs/heads/main\ncommitter a <a@invalid> 1 +0000\ndata 3\ntwo\nD big\n\n")
	fixtureGit(t, root, "reset", "--quiet", "--hard", "main")
	s, err := Prepare(t.Context(), root, Selection{Stopped: true}, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.large {
		t.Fatalf("the difference on a large base was kept: %+v", s.Omitted())
	}
	published(t, partsOf(t, s))
}
