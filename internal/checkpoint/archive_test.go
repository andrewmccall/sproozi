package checkpoint

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

const (
	chatA = "0a000000-0000-4000-8000-00000000000a"
	chatB = "0b000000-0000-4000-8000-00000000000b"
	chatC = "0c000000-0000-4000-8000-00000000000c"
)

var chatDate = time.Date(2026, 3, 1, 10, 0, 0, 123456000, time.UTC)

const (
	checkpointLimit = int64(8 << 20)
	// checkpointArtifactDir holds what the releases before 0.4.0 saved.
	checkpointArtifactDir = "testdata/checkpoint-artifacts"
)

func codexChat(chat string) string {
	return "sessions/2026/03/01/rollout-2026-03-01T10-00-00-" + chat + ".jsonl"
}

// chatHome is one agent's home: what a save keeps of it, oldest first, and what
// it doesn't. Every home also gets the marked sign-in.
type chatHome struct {
	kind  harness.NativeKind
	main  func(chat string) string
	kept  []string
	never []string
}

const signInMark = "MARKED-SIGN-IN"

var chatHomes = []chatHome{
	{harness.NativeCodex, codexChat,
		[]string{"archived_sessions/rollout-2026-01-01T10-00-00-" + chatC + ".jsonl", "session_index.jsonl",
			"sessions/2026/03/01/rollout-2026-03-01T11-00-00-" + chatA + "_0d000000-0000-4000-8000-00000000000d.jsonl"},
		[]string{"auth.json", "config.toml", "AGENTS.md", "history.jsonl", "hooks.json", "log/codex-tui.log", "state_5.sqlite",
			"sessions/2026/03/01/notes.jsonl", "sessions/auth.json", "memories/MEMORY.md", "skills/x/SKILL.md"}},
	{harness.NativeClaude, func(chat string) string { return "projects/-workspace-session-workspace/" + chat + ".jsonl" },
		[]string{"projects/-workspace-session-workspace/" + chatA + "/custom-title.json",
			"projects/-workspace-session-workspace/" + chatA + "/subagents/agent-1.jsonl",
			"projects/-workspace-session-workspace/" + chatA + "/tool-results/image-0f.png"},
		[]string{".credentials.json", ".claude.json", "settings.json", "CLAUDE.md", "history.jsonl", "hooks/run.sh",
			"projects/-workspace-session-workspace/memory/MEMORY.md", "projects/-workspace-session-workspace/settings.json",
			"projects/-workspace-session-workspace/" + chatA + "/settings.json", "file-history/x", "skills/x/SKILL.md"}},
	{harness.NativeCopilot, func(chat string) string { return "session-state/" + chat + "/events.jsonl" },
		[]string{"session-state/" + chatA + "/workspace.yaml", "session-state/" + chatA + "/plan.md",
			"session-state/" + chatA + "/checkpoints/index.md", "session-state/" + chatA + "/files/photo.png",
			"session-state/" + chatA + "/research/notes.md"},
		[]string{"config.json", "mcp-config.json", "copilot-instructions.md", "session-store.db",
			"session-state/" + chatA + "/inuse.12.lock", "session-state/" + chatA + "/session.db",
			"session-state/" + chatA + "/rewind-snapshots/index.json"}},
}

func put(t *testing.T, root, name, data string, at time.Time) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
}

// smallWorkspace is a snapshot of a repository with one file.
func smallWorkspace(t *testing.T) *workspace.Snapshot {
	t.Helper()
	s, err := workspace.PrepareEmpty(t.Context(), testutil.PrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm() != 0o700 {
				t.Errorf("%s has mode %v", name, info.Mode())
			}
			return nil
		}
		if info.Mode() != 0o600 {
			t.Errorf("%s has mode %v", name, info.Mode())
		}
		data, err := fs.ReadFile(os.DirFS(root), name)
		tree[name] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// Every chat file comes back as it was, at its place and with its date, and nothing
// else of the agent's home does.
func TestArchiveKeepsEveryChatAndNothingElse(t *testing.T) {
	t.Parallel()
	files := smallWorkspace(t)
	for _, tc := range chatHomes {
		t.Run(string(tc.kind), func(t *testing.T) {
			t.Parallel()
			home := testutil.PrivateDir(t)
			want, at := map[string]string{}, chatDate
			for _, name := range append([]string{tc.main(chatA), tc.main(chatB)}, tc.kept...) {
				want[name] = "{\"of\":\"" + name + "\"}\n"
				put(t, home, name, want[name], at)
				at = at.Add(time.Minute)
			}
			for _, name := range tc.never {
				put(t, home, name, signInMark+"\n", at)
			}
			// A last row that a kill cut short, longer than one look back reads.
			whole := want[tc.main(chatB)]
			put(t, home, tc.main(chatB), whole+strings.Repeat("x", 200<<10), chatDate.Add(time.Minute))
			var out bytes.Buffer
			wrote, err := Write(t.Context(), &out, Contents{Harness: tc.kind, Workspace: files, Home: home,
				Open: Open{ThreadID: chatA, TurnID: "turn"}}, checkpointLimit)
			if err != nil {
				t.Fatal(err)
			}
			r, err := NewReader(bytes.NewReader(out.Bytes()), checkpointLimit)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if r.Summary.ThreadID != chatA || r.Summary.TurnID != "turn" || r.Summary.Bytes != wrote.Bytes || r.Summary.LeftOut != nil {
				t.Fatalf("summary %+v, wrote %+v", r.Summary, wrote)
			}
			target := filepath.Join(testutil.PrivateDir(t), "session")
			if err = r.Restore(t.Context(), tc.kind, target, ""); err != nil {
				t.Fatal(err)
			}
			directory, _ := harness.NativeDirectory(tc.kind)
			if got := treeOf(t, filepath.Join(target, directory)); !maps.Equal(got, want) {
				t.Fatalf("restored %v\nwant %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
			}
			info, err := os.Stat(filepath.Join(target, directory, filepath.FromSlash(tc.main(chatA))))
			if err != nil || !info.ModTime().Equal(chatDate) {
				t.Fatalf("its date is %v, %v", info.ModTime(), err)
			}
			if _, err = os.Stat(filepath.Join(target, "workspace", ".git")); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(unpacked(t, out.Bytes()), []byte(signInMark)) {
				t.Fatal("the archive holds something else of the home")
			}
			checked, err := NewReader(bytes.NewReader(out.Bytes()), checkpointLimit)
			if err != nil {
				t.Fatal(err)
			}
			defer checked.Close()
			if err = checked.Check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func unpacked(t *testing.T, archive []byte) []byte {
	t.Helper()
	z, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// One file that can't be saved costs no other chat anything, and is named.
func TestArchiveNamesWhatItLeavesOut(t *testing.T) {
	t.Parallel()
	home, outside := testutil.PrivateDir(t), filepath.Join(testutil.PrivateDir(t), "elsewhere")
	main := chatHomes[1].main
	put(t, filepath.Dir(outside), "elsewhere", signInMark+"\n", chatDate)
	put(t, home, main(chatA), "{}\n", chatDate)
	put(t, home, main(chatB), "half a first row", chatDate)
	put(t, home, "projects/p/"+chatA+"/tool-results/a\x1b[31mb", "x", chatDate)
	put(t, home, "projects/p/"+chatA+"/tool-results/unreadable", "x", chatDate)
	put(t, home, "projects/p/"+chatA+"/tool-results/changed", "x", chatDate)
	if err := os.Chmod(filepath.Join(home, "projects/p", chatA, "tool-results/unreadable"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, filepath.FromSlash(main(chatC)))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(home, "projects", "linked")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s, err := Write(t.Context(), &out, Contents{Harness: harness.NativeClaude, Workspace: smallWorkspace(t), Home: home,
		Open: Open{ThreadID: chatB, TurnID: "turn"}, Skip: []string{"projects/p/" + chatA + "/tool-results/changed"}}, checkpointLimit)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range s.LeftOut.Listed {
		got[filepath.Base(f.Path)] = f.Reason
	}
	want := map[string]string{chatB + ".jsonl": leftNoRow, chatC + ".jsonl": leftNotRegular, "a?[31mb": leftName, "changed": leftChanged}
	if !maps.Equal(got, want) || s.LeftOut.Count != len(want) {
		t.Errorf("left out %v, want %v", got, want)
	}
	if s.ThreadID != "" || s.TurnID != "" {
		t.Errorf("it opens %q, which it lacks", s.ThreadID)
	}
	// Its owner reads a file that is closed to them, and its mode is given back.
	if info, err := os.Lstat(filepath.Join(home, "projects/p", chatA, "tool-results/unreadable")); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("the closed file was left open: %v", err)
	}
	if data := unpacked(t, out.Bytes()); !bytes.Contains(data, []byte("tool-results/unreadable")) {
		t.Error("the closed file of a chat wasn't saved")
	}
	if data := unpacked(t, out.Bytes()); bytes.Contains(data, []byte(signInMark)) || !bytes.Contains(data, []byte(chatsDir+main(chatA))) {
		t.Error("it holds what a link names, or lacks the chat beside it")
	}
}

// A chat that changes after the summary was written fails that try by its name, so
// that the next leaves it out.
func TestArchiveNamesAChatThatChanges(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(string) error{
		"gone":   os.Remove,
		"longer": func(file string) error { return os.WriteFile(file, []byte("{}\n{}\n"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := testutil.PrivateDir(t)
			put(t, home, codexChat(chatA), "{}\n", chatDate)
			c := Contents{Harness: harness.NativeCodex, Workspace: smallWorkspace(t), Home: home}
			hook := &onWrite{do: func() error { return change(filepath.Join(home, filepath.FromSlash(codexChat(chatA)))) }}
			_, err := c.writeTar(t.Context(), hook, checkpointLimit)
			var changed *ChatChanged
			if !errors.As(err, &changed) || changed.Path != codexChat(chatA) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// onWrite calls do before the first byte.
type onWrite struct {
	do   func() error
	done bool
}

func (w *onWrite) Write(data []byte) (int, error) {
	if !w.done {
		w.done = true
		if err := w.do(); err != nil {
			return 0, err
		}
	}
	return len(data), nil
}

// With too little room the chat to open comes first and then the one used last. A
// chat that goes on from another's file takes it along, and it counts once.
func TestArchiveLeavesOutTheOldestChats(t *testing.T) {
	t.Parallel()
	row := func(base string) string {
		if base != "" {
			base = `,"history_base":{"thread_id":"` + base + `","end_byte_offset":10}`
		}
		return `{"type":"session_meta","payload":{"id":"x"` + base + `}}` + "\n"
	}
	home := testutil.PrivateDir(t)
	put(t, home, codexChat(chatA), row("")+strings.Repeat("a", 999)+"\n", chatDate)
	put(t, home, codexChat(chatB), row(chatA)+strings.Repeat("b", 99)+"\n", chatDate.Add(3*time.Hour))
	put(t, home, codexChat(chatC), row("")+strings.Repeat("c", 499)+"\n", chatDate.Add(2*time.Hour))
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	h, _ := harness.Managed(harness.NativeCodex)
	files, err := readChats(t.Context(), root.FS(), Contents{}, h.Chats, 1<<20, &LeftOut{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		room       int64
		open       string
		want, left []string
	}{
		{1 << 20, chatC, []string{chatC, chatB, chatA}, nil},
		{1700, chatC, []string{chatC, chatA}, []string{chatB}},
		{1400, chatB, []string{chatB, chatA}, []string{chatC}},
		{700, chatB, []string{chatC}, []string{chatB, chatA}},
		{1400, "", []string{chatB, chatA}, []string{chatC}},
	} {
		left := &LeftOut{}
		var got, not []string
		for _, f := range choose(t.Context(), files, h.Chats, tc.open, tc.room, left) {
			got = append(got, f.chat)
		}
		for _, f := range left.Listed {
			not = append(not, f.Chat)
		}
		if !slices.Equal(got, tc.want) || !slices.Equal(not, tc.left) {
			t.Errorf("room %d, open %s: kept %v, left out %v", tc.room, tc.open, got, not)
		}
	}
}

type entry struct {
	header tar.Header
	body   string
}

// pack writes entries as an archive, and whatever comes after them.
func pack(t testing.TB, entries []entry, after []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	z, err := zstd.NewWriter(&out, zstd.WithWindowSize(archiveWindow))
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(z)
	for _, e := range entries {
		if e.header.Typeflag == tar.TypeReg {
			e.header.Size = int64(len(e.body))
		}
		if err = w.WriteHeader(&e.header); err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = z.Write(after); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// entriesOf takes an archive apart, so that a test can change it.
func entriesOf(t testing.TB, archive []byte) []entry {
	t.Helper()
	z, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	r := tar.NewReader(z)
	var entries []entry
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry{*h, string(body)})
	}
}

// codexArchive is an archive of two chats, the last of its entries.
func codexArchive(t testing.TB, files *workspace.Snapshot, home string) []byte {
	t.Helper()
	for i, chat := range []string{chatA, chatB} {
		name := filepath.Join(home, filepath.FromSlash(codexChat(chat)))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("{\"x\":1}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := chatDate.Add(-time.Duration(i) * time.Hour)
		if err := os.Chtimes(name, at, at); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if _, err := Write(t.Context(), &out, Contents{Harness: harness.NativeCodex, Workspace: files, Home: home,
		Open: Open{ThreadID: chatA}}, checkpointLimit); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestReaderRefusesWhatWriteNeverMakes(t *testing.T) {
	t.Parallel()
	good := entriesOf(t, codexArchive(t, smallWorkspace(t), testutil.PrivateDir(t)))
	rename := func(name string) func([]entry) []entry {
		return func(e []entry) []entry { e[len(e)-1].header.Name = name; return e }
	}
	replace := func(old, with string) func([]entry) []entry {
		return func(e []entry) []entry {
			if !strings.Contains(e[0].body, old) {
				t.Errorf("the summary has no %s: %s", old, e[0].body)
			}
			e[0].body = strings.Replace(e[0].body, old, with, 1)
			return e
		}
	}
	kind := func(flag byte, link string) func([]entry) []entry {
		return func(e []entry) []entry {
			last := &e[len(e)-1]
			last.header.Typeflag, last.header.Linkname, last.header.Size, last.body = flag, link, 0, ""
			return e
		}
	}
	for name, change := range map[string]func([]entry) []entry{
		"a path above":        rename(chatsDir + "../../../etc/passwd"),
		"a path above inside": rename(chatsDir + "sessions/2026/03/01/../../../../auth.json"),
		"an absolute path":    rename("/" + chatsDir + codexChat(chatB)),
		"a sign-in":           rename(chatsDir + "auth.json"),
		"settings":            rename(chatsDir + "config.toml"),
		"another agent's":     rename(chatsDir + chatHomes[1].main(chatB)),
		"the same file twice": rename(chatsDir + codexChat(chatA)),
		"a second workspace":  rename(workspaceDir + "manifest.json"),
		"a link":              kind(tar.TypeSymlink, "/etc/passwd"),
		"a hard link":         kind(tar.TypeLink, summaryEntry),
		"a device":            kind(tar.TypeChar, ""),
		"a directory":         kind(tar.TypeDir, ""),
		"an executable":       func(e []entry) []entry { e[len(e)-1].header.Mode = 0o700; return e },
		"an option": func(e []entry) []entry {
			e[len(e)-1].header.PAXRecords = map[string]string{"SCHILY.xattr.user.x": "y"}
			return e
		},
		"more than it says":    func(e []entry) []entry { e[len(e)-1].body += "x"; return e },
		"less than it says":    func(e []entry) []entry { e[len(e)-1].body = ""; return e },
		"no chat to open":      func(e []entry) []entry { return slices.Delete(e, len(e)-2, len(e)-1) },
		"no workspace":         func(e []entry) []entry { return slices.Delete(e, 1, len(e)-2) },
		"no summary":           func(e []entry) []entry { return e[1:] },
		"only a summary":       func(e []entry) []entry { return e[:1] },
		"a size without end":   replace(`"bytes":`, `"bytes":9`),
		"another version":      replace(`"version":3`, `"version":4`),
		"another agent":        replace(`"harness":"codex"`, `"harness":"claude-code"`),
		"an ID that is a path": replace(`"threadId":"0a`, `"threadId":"..`),
		"an unknown field":     replace(`"version":3`, `"version":3,"hooks":[]`),
		"a summary of 2 MiB":   func(e []entry) []entry { e[0].body += strings.Repeat(" ", 2<<20); return e },
		"something in between": func(e []entry) []entry {
			return slices.Insert(e, 1, entry{tar.Header{Name: "x", Mode: 0o600, Typeflag: tar.TypeReg}, ""})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			archive := pack(t, change(slices.Clone(good)), nil)
			parent := testutil.PrivateDir(t)
			for _, read := range []func(*Reader) error{(*Reader).Check, func(r *Reader) error {
				return r.Restore(t.Context(), harness.NativeCodex, filepath.Join(parent, "session"), "")
			}} {
				r, err := NewReader(bytes.NewReader(archive), checkpointLimit)
				if err == nil {
					err = read(r)
					r.Close()
				}
				if err == nil {
					t.Fatal("it was accepted")
				}
			}
			if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
				t.Fatalf("it left %v, %v", left, err)
			}
		})
	}
	// Bytes after the end, and a small archive that unpacks without end.
	for name, after := range map[string][]byte{"data after it": []byte("x"), "endless": make([]byte, 64<<20)} {
		r, err := NewReader(bytes.NewReader(pack(t, good, after)), checkpointLimit)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.Check(); err == nil {
			t.Errorf("%s was accepted", name)
		}
		r.Close()
	}
	archive := pack(t, good, nil)
	for _, cut := range []int{1, len(archive) / 2, len(archive) - 1} {
		r, err := NewReader(bytes.NewReader(archive[:cut]), checkpointLimit)
		if err == nil {
			err = r.Check()
			r.Close()
		}
		if err == nil {
			t.Errorf("it was accepted with %d of its %d bytes", cut, len(archive))
		}
	}
	if _, err := NewReader(bytes.NewReader(archive), 10); !errors.Is(err, harness.ErrStateTooLarge) {
		t.Errorf("one over the limit gave %v", err)
	}
}

func FuzzReader(f *testing.F) {
	s, err := workspace.PrepareEmpty(f.Context(), testutil.PrivateDir(f))
	if err != nil {
		f.Fatal(err)
	}
	good := codexArchive(f, s, testutil.PrivateDir(f))
	s.Close()
	z, err := zstd.NewReader(bytes.NewReader(good))
	if err != nil {
		f.Fatal(err)
	}
	plain, err := io.ReadAll(z)
	z.Close()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(plain)
	for _, name := range []string{"codex-version-1.json", "claude-code-version-2.json", "copilot-version-2.json"} {
		old, err := os.ReadFile(filepath.Join(checkpointArtifactDir, name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(old)
	}
	const limit = 1 << 20
	f.Fuzz(func(t *testing.T, data []byte) {
		// The tar stream itself, so that a change is one to an entry.
		r, err := newReader(bytes.NewReader(data), func() {}, newDigested(bytes.NewReader(nil)), limit)
		if len(data) > 0 && data[0] == '{' {
			r, err = NewReader(bytes.NewReader(data), limit)
		}
		if err != nil {
			return
		}
		defer r.Close()
		if r.Check() == nil && r.Summary.Bytes > limit {
			t.Fatalf("accepted %d bytes", r.Summary.Bytes)
		}
	})
}

// What v0.3.2 and the release before its format saved can still be resumed: these
// artifacts are in that release's own tests.
func TestReaderReadsWhatEarlierReleasesSaved(t *testing.T) {
	t.Parallel()
	artifacts, err := filepath.Glob(filepath.Join(checkpointArtifactDir, "*.json"))
	if err != nil || len(artifacts) == 0 {
		t.Fatalf("no artifacts: %v", err)
	}
	for _, name := range append(artifacts, "testdata/checkpoint-workspace.tar") {
		t.Run(filepath.Base(name), func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			want, kind := map[string]string{}, harness.NativeCodex
			open := Open{}
			if data[0] == '{' {
				old, err := decodeArtifact(data)
				if err != nil {
					t.Fatal(err)
				}
				kind = old.Harness
				state, err := old.state()
				if err != nil {
					t.Fatal(err)
				}
				turn, turnErr := state.FinalTurn(checkpointLimit)
				text, err := state.FinalText(checkpointLimit)
				if err = errors.Join(turnErr, err); err != nil {
					t.Fatal(err)
				}
				open = Open{ThreadID: state.Thread(), TurnID: turn, FinalText: text}
				for _, f := range old.files() {
					want[f.Path] = string(f.Rollout)
				}
			}
			for _, restore := range []bool{false, true} {
				r, err := NewReader(bytes.NewReader(data), checkpointLimit)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if r.Summary.Open != open {
					t.Errorf("it opens %+v, want %+v", r.Summary.Open, open)
				}
				if !restore {
					if err = r.Check(); err != nil {
						t.Fatal(err)
					}
					continue
				}
				target := filepath.Join(testutil.PrivateDir(t), "session")
				if err = r.Restore(t.Context(), kind, target, ""); err != nil {
					t.Fatal(err)
				}
				directory, _ := harness.NativeDirectory(kind)
				if got := treeOf(t, filepath.Join(target, directory)); !maps.Equal(got, want) {
					t.Errorf("restored %v", slices.Sorted(maps.Keys(got)))
				}
				if out, err := exec.Command("git", "-C", filepath.Join(target, "workspace"), "status", "--porcelain").CombinedOutput(); err != nil {
					t.Errorf("git: %v %s", err, out)
				}
			}
		})
	}
}

// A chat is written only where there was nothing: one name that comes twice, or a file
// that is already there, never replaces what was written first.
func TestARestoredChatNeverReplacesAFile(t *testing.T) {
	t.Parallel()
	dir := testutil.PrivateDir(t)
	home, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()
	name := codexChat(chatA)
	if err = restoreChat(home, name, chatDate, strings.NewReader("first\n")); err != nil {
		t.Fatal(err)
	}
	if err = restoreChat(home, name, chatDate, strings.NewReader("second\n")); err == nil {
		t.Error("the second was written over the first")
	}
	if got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))); err != nil || string(got) != "first\n" {
		t.Errorf("it holds %q, %v", got, err)
	}
}

// Another chat's tool results that don't fit beside the rest are left out and named,
// as the chat's own file would be, while its transcript is saved.
func TestAChatsToolResultsThatDontFitAreNamed(t *testing.T) {
	t.Parallel()
	home := testutil.PrivateDir(t)
	dir := "projects/-workspace-session-workspace/"
	pad := dir + chatA + "/tool-results/pad.txt"
	put(t, home, dir+chatB+".jsonl", "{\"type\":\"user\"}\n", chatDate)
	put(t, home, dir+chatA+".jsonl", "{\"type\":\"user\"}\n", chatDate.Add(-time.Hour))
	put(t, home, pad, strings.Repeat("x", 3<<20), chatDate.Add(-time.Hour))
	files := smallWorkspace(t)
	var out bytes.Buffer
	s, err := Write(t.Context(), &out, Contents{Harness: harness.NativeClaude, Workspace: files, Home: home,
		Open: Open{ThreadID: chatB}}, files.Needs()+1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if s.LeftOut == nil || s.LeftOut.Count != 1 || s.LeftOut.Listed[0].Path != pad || s.LeftOut.Listed[0].Chat != chatA {
		t.Fatalf("left out %+v", s.LeftOut)
	}
	r, err := NewReader(bytes.NewReader(out.Bytes()), checkpointLimit)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	target := filepath.Join(testutil.PrivateDir(t), "session")
	if err = r.Restore(t.Context(), harness.NativeClaude, target, ""); err != nil {
		t.Fatal(err)
	}
	native, err := harness.NativeDirectory(harness.NativeClaude)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(target, native, filepath.FromSlash(dir+chatA+".jsonl"))); err != nil {
		t.Errorf("its transcript: %v", err)
	}
	if left := r.Metadata().LeftOut; left == nil || left.Count != 1 {
		t.Errorf("what it says it left out: %+v", left)
	}
}
