package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

type part struct {
	name string
	body []byte
}

// partsOf writes a snapshot into memory, and checks the sizes it says.
func partsOf(t *testing.T, s *Snapshot) []part {
	t.Helper()
	var parts []part
	total := int64(0)
	err := s.WriteTo(t.Context(), func(name string, size int64, body io.Reader) error {
		data, err := io.ReadAll(body)
		if err == nil && int64(len(data)) != size {
			t.Errorf("%s has %d bytes, not the %d it says", name, len(data), size)
		}
		total += size
		parts = append(parts, part{name, data})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != s.Size() {
		t.Errorf("the snapshot wrote %d bytes, not the %d it says", total, s.Size())
	}
	return parts
}

func sourceOf(parts []part) Source {
	return func() (string, int64, io.Reader, error) {
		if len(parts) == 0 {
			return "", 0, nil, io.EOF
		}
		p := parts[0]
		parts = parts[1:]
		return p.name, int64(len(p.body)), bytes.NewReader(p.body), nil
	}
}

func prepared(t *testing.T, root string, take Selection) *Snapshot {
	t.Helper()
	s, err := Prepare(t.Context(), root, take, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// captured writes the snapshot that Prepare made, if it did.
func captured(t *testing.T, s *Snapshot, err error) ([]part, error) {
	t.Helper()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return partsOf(t, s), nil
}

func capture(t *testing.T, root string, ignored ...string) ([]part, error) {
	t.Helper()
	s, err := Prepare(t.Context(), root, Selection{Ignored: ignored}, testLimit)
	return captured(t, s, err)
}

func captureLocal(t *testing.T, root string, ignored ...string) ([]part, error) {
	t.Helper()
	s, err := PrepareLocal(t.Context(), root, ignored, testLimit)
	return captured(t, s, err)
}

// published is the workspace that parts hold.
func published(t *testing.T, parts []part) string {
	t.Helper()
	target := filepath.Join(testutil.PrivateDir(t), "restored")
	if _, err := Publish(t.Context(), sourceOf(parts), target, testLimit); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestSnapshotKeepsEveryState(t *testing.T) {
	// Not parallel: one case replaces packMemory.
	for name, change := range map[string]func(t *testing.T, root string){
		"as it is":      func(*testing.T, string) {},
		"detached":      func(t *testing.T, root string) { fixtureGit(t, root, "checkout", "--quiet", "--detach") },
		"packed":        func(t *testing.T, root string) { fixtureGit(t, root, "gc", "--quiet") },
		"annotated tag": func(t *testing.T, root string) { fixtureGit(t, root, "tag", "-a", "v2", "-m", "two") },
		"a pack made twice": func(t *testing.T, _ string) {
			packMemory = 10
			t.Cleanup(func() { packMemory = defaultPackMemory })
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := newFixture(t)
			change(t, root)
			asIs := func(root string) string {
				return strings.Join([]string{fixtureGit(t, root, "status", "--porcelain", "--untracked-files=all"),
					fixtureGit(t, root, "diff", "--binary"), fixtureGit(t, root, "diff", "--binary", "--cached"),
					fixtureGit(t, root, "show-ref", "--head", "--dereference"), fixtureGit(t, root, "branch", "--show-current"),
					fixtureGit(t, root, "log", "--format=%H", "--all")}, "\n--\n")
			}
			want := asIs(root)
			parts := partsOf(t, prepared(t, root, Selection{Ignored: []string{"ignored.dat"}}))
			if got := asIs(root); got != want {
				t.Fatalf("the snapshot changed its source:\n%s", got)
			}
			if _, err := Check(sourceOf(parts)); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(testutil.PrivateDir(t), "workspace")
			meta, err := Publish(t.Context(), sourceOf(parts), target, testLimit)
			if err != nil {
				t.Fatal(err)
			}
			if got := asIs(target); got != want {
				t.Fatalf("restored:\n%s\nwant:\n%s", got, want)
			}
			if meta.Revision != fixtureGit(t, root, "rev-parse", "HEAD") {
				t.Fatalf("metadata %+v", meta)
			}
			for _, file := range []string{"ignored.dat", "loose/runner"} {
				info, err := os.Stat(filepath.Join(target, file))
				if err != nil || info.Mode().Perm() != 0o755 {
					t.Fatalf("%s: %v %v", file, info, err)
				}
			}
			// It can be saved again as it is.
			_ = partsOf(t, prepared(t, target, Selection{Stopped: true}))
		})
	}
}

// A person's own workspace that takes more than the limit is refused before anything
// is written. Of a stopped visit's, a file that claims more than it holds is left out
// and named, and a file's committed content may unpack to more than the limit.
func TestSnapshotCountsWhatItSaves(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	size := prepared(t, root, Selection{}).Needs()
	if _, err := Prepare(t.Context(), root, Selection{}, size-1); !errors.Is(err, ErrByteLimit) {
		t.Errorf("a byte too many gave %v", err)
	}
	s, err := Prepare(t.Context(), root, Selection{}, size)
	if err != nil {
		t.Fatalf("its own size does not fit: %v", err)
	}
	s.Close()
	sparse := filepath.Join(root, "sparse")
	if err := os.WriteFile(sparse, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, testLimit+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(t.Context(), root, Selection{}, testLimit); !errors.Is(err, ErrByteLimit) {
		t.Errorf("a sparse file gave %v", err)
	}
	taken := prepared(t, root, Selection{Stopped: true})
	if got := taken.Omitted().Listed; len(got) != 1 || got[0].Path != "sparse" || !strings.HasPrefix(got[0].Reason, reasonTooLarge) {
		t.Errorf("left out %+v", got)
	}
	restored := published(t, partsOf(t, taken))
	if _, err := os.Stat(filepath.Join(restored, "note.txt")); err != nil {
		t.Error(err)
	}
	fixtureGit(t, root, "add", "sparse")
	fixtureGit(t, root, "commit", "--quiet", "-m", "large")
	if err := os.Remove(sparse); err != nil {
		t.Fatal(err)
	}
	restored = published(t, partsOf(t, prepared(t, root, Selection{Stopped: true})))
	if got := fixtureGit(t, restored, "cat-file", "-s", "HEAD:sparse"); strings.TrimSpace(got) != fmt.Sprint(testLimit+1) {
		t.Errorf("the large object has %s bytes", got)
	}
}

// Nobody can repair a stopped visit's repository, so what can't be saved of it costs
// neither the files nor, when only the index is wrong, the commits. A restore takes no
// more than was counted.
func TestAStoppedVisitKeepsItsFilesWhateverItsRepositoryIs(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change  func(t *testing.T, root string)
		within  time.Duration
		path    string
		reason  string
		commits bool
	}{
		"as it was": {change: func(*testing.T, string) {}, commits: true},
		"unfinished merge": {path: ".git/index", reason: reasonIndex, commits: true, change: func(t *testing.T, root string) {
			fixtureGit(t, root, "checkout", "--quiet", "-f", "-b", "theirs")
			for _, text := range []string{"theirs", "ours"} {
				mustWrite(t, filepath.Join(root, "merged.txt"), text)
				fixtureGit(t, root, "add", "merged.txt")
				fixtureGit(t, root, "commit", "--quiet", "-m", text)
				if text == "theirs" {
					fixtureGit(t, root, "checkout", "--quiet", "-b", "ours", "HEAD~1")
				}
			}
			merge := exec.Command("git", "-C", root, "-c", "user.name=a", "-c", "user.email=a@invalid", "merge", "theirs")
			if err := merge.Run(); err == nil {
				t.Fatal("the merge has no conflict")
			}
		}},
		"unreadable index": {path: ".git/index", reason: reasonIndex, commits: true, change: func(t *testing.T, root string) {
			mustWrite(t, filepath.Join(root, ".git", "index"), "damaged")
		}},
		"damaged history": {path: ".git", reason: "damaged", change: func(t *testing.T, root string) {
			id := strings.TrimSpace(fixtureGit(t, root, "rev-parse", "HEAD^{tree}"))
			if err := os.Remove(filepath.Join(root, ".git", "objects", id[:2], id[2:])); err != nil {
				t.Fatal(err)
			}
		}},
		"no repository": {path: ".git", reason: "there is none", change: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := newFixture(t)
			test.change(t, root)
			s := prepared(t, root, Selection{Stopped: true})
			var got Omission
			if o := s.Omitted(); o.Count > 0 {
				got = o.Listed[0]
			}
			if got.Path != test.path || !strings.Contains(got.Reason, test.reason) {
				t.Errorf("left out %+v", s.Omitted())
			}
			restored := published(t, partsOf(t, s))
			want, err := os.ReadFile(filepath.Join(root, "note.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(restored, "note.txt")); err != nil || !bytes.Equal(data, want) {
				t.Errorf("note.txt: %q, %v", data, err)
			}
			if test.commits && fixtureGit(t, restored, "rev-parse", "HEAD") != fixtureGit(t, root, "rev-parse", "HEAD") {
				t.Error("the commits were lost")
			}
			var written int64
			if err := filepath.WalkDir(restored, func(_ string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					info, statErr := d.Info()
					if statErr != nil {
						return statErr
					}
					written += info.Size()
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if written > s.Needs() {
				t.Errorf("a restore wrote %d bytes, more than the %d that were counted", written, s.Needs())
			}
		})
	}
}

// History that can't be checked in its share of the time is left out, and the files
// are still saved in the rest.
func TestAStoppedVisitsHistoryHasATimeLimit(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	s := &Snapshot{root: root, scratch: testutil.PrivateDir(t), share: time.Nanosecond}
	s.git = gitRunner{home: s.scratch, limit: maxListing}
	if err := s.stoppedGit(t.Context(), testLimit); err != nil {
		t.Fatal(err)
	}
	if got := s.Omitted().Listed; len(got) != 1 || !strings.Contains(got[0].Reason, "too long") {
		t.Errorf("left out %+v", got)
	}
}

func mustWrite(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRefusesAFileThatChanges(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	s := prepared(t, root, Selection{})
	writeFixture(t, root, "note.txt", []byte("changed!\n"), 0o644)
	err := s.WriteTo(t.Context(), func(_ string, _ int64, body io.Reader) error {
		_, err := io.Copy(io.Discard, body)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), `"note.txt" changed`) {
		t.Fatalf("got %v", err)
	}
}

func TestPublishRefusesWhatCaptureNeverWrites(t *testing.T) {
	t.Parallel()
	good := partsOf(t, prepared(t, newFixture(t), Selection{}))
	replace := func(old, with string) func([]part) []part {
		return func(parts []part) []part {
			if !bytes.Contains(parts[0].body, []byte(old)) {
				t.Errorf("the manifest has no %s", old)
			}
			parts[0].body = bytes.Replace(parts[0].body, []byte(old), []byte(with), 1)
			return parts
		}
	}
	for name, change := range map[string]func([]part) []part{
		"no parts":           func([]part) []part { return nil },
		"no pack":            func(p []part) []part { return p[:1] },
		"a file less":        func(p []part) []part { return p[:len(p)-1] },
		"files in no order":  func(p []part) []part { p[2], p[3] = p[3], p[2]; return p },
		"a cut pack":         func(p []part) []part { p[1].body = p[1].body[:len(p[1].body)-1]; return p },
		"a changed pack":     func(p []part) []part { p[1].body = bytes.Clone(p[1].body); p[1].body[40] ^= 1; return p },
		"path above":         replace(`"path":"note.txt"`, `"path":"../note.txt"`),
		"path in .git":       replace(`"path":"note.txt"`, `"path":".git/hooks/post-checkout"`),
		"two of a name":      replace(`"path":"note.txt"`, `"path":"new.txt"`),
		"file as directory":  replace(`"path":"note.txt"`, `"path":"loose/runner/x"`),
		"a device's name":    replace(`"path":"note.txt"`, `"path":"CON.txt"`),
		"a name with a dot":  replace(`"path":"note.txt"`, `"path":"invalid."`),
		"a name's alias":     replace(`"path":"note.txt"`, `"path":"NEW.txt"`),
		"a key repeated":     replace(`"version":2`, `"version":2,"Head":"x"`),
		"a setuid file":      replace(`"mode":420`, `"mode":2541`),
		"unknown field":      replace(`"version":2`, `"version":2,"hooks":"x"`),
		"another version":    replace(`"version":2`, `"version":3`),
		"a branch elsewhere": replace(`"branch":"refs/heads/main"`, `"branch":"refs/heads/gone"`),
		"a command as a ref": replace(`"name":"refs/heads/other"`, `"name":"refs/heads/x\ndelete refs/heads/main"`),
		"a ref of nothing":   replace(`"name":"refs/tags/v1","id":"`, `"name":"refs/tags/v1","id":"0000000000`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := testutil.PrivateDir(t)
			target := filepath.Join(parent, "workspace")
			if _, err := Publish(t.Context(), sourceOf(change(append([]part(nil), good...))), target, testLimit); err == nil {
				t.Fatal("it was published")
			}
			if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
				t.Fatalf("it left %v, %v", left, err)
			}
		})
	}
}

func TestPublishReplacesNothing(t *testing.T) {
	t.Parallel()
	existing := testutil.PrivateDir(t)
	writeFixture(t, existing, "sentinel", []byte("original"), 0o600)
	if _, err := Publish(t.Context(), sourceOf(partsOf(t, prepared(t, newFixture(t), Selection{}))), existing, testLimit); err == nil {
		t.Fatal("overwrote a directory")
	}
	assertFile(t, existing, "sentinel", []byte("original"))
}

func TestSnapshotsMadeFromAnother(t *testing.T) {
	t.Parallel()
	root, scratch := newFixture(t), testutil.PrivateDir(t)
	parts := partsOf(t, prepared(t, root, Selection{}))
	head := fixtureGit(t, root, "rev-parse", "HEAD")
	if _, err := PrepareRevision(t.Context(), sourceOf(parts), strings.Repeat("0", 40), scratch, testLimit); err == nil {
		t.Error("another revision was prepared")
	}
	clean, err := PrepareRevision(t.Context(), sourceOf(parts), head, scratch, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := PrepareEmpty(t.Context(), scratch)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Snapshot{clean, empty} {
		target := filepath.Join(testutil.PrivateDir(t), "workspace")
		if _, err := Publish(t.Context(), sourceOf(partsOf(t, s)), target, testLimit); err != nil {
			t.Fatal(err)
		}
		if status := fixtureGit(t, target, "status", "--porcelain"); status != "" {
			t.Errorf("not clean: %s", status)
		}
		s.Close()
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
		t.Errorf("scratch holds %v, %v", left, err)
	}
}
