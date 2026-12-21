package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Whatever an agent left in its home and its workspace, a capture saves what it can,
// names the rest, and the reader takes what it wrote.
func TestWhatACaptureWritesIsRead(t *testing.T) {
	t.Parallel()
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			captureAnything(t, seed)
		})
	}
}

func FuzzWhatACaptureWritesIsRead(f *testing.F) {
	f.Add(uint64(100))
	f.Fuzz(captureAnything)
}

func captureAnything(t *testing.T, seed uint64) {
	const limit = 1 << 20
	r := rand.New(rand.NewPCG(seed, 1))
	one := func(of ...string) string { return of[r.IntN(len(of))] }
	kind := chatHomes[r.IntN(len(chatHomes))]
	home, root := testutil.PrivateDir(t), testutil.PrivateDir(t)
	odd := func() string {
		return one("README.md", "readme.md", "a/b", "A/b", "a", "caf\u00e9", "cafe\u0301", "x\x1b[2Jy", "back\\slash", "CON", "dot.", " space ",
			"\xff\xfe", "caf\xe8", "caf\xe9", "Caf\xe9", "new\nline", strings.Repeat("d", 200), strings.Repeat("e/", 300)+"f", strings.Repeat(strings.Repeat("g", 200)+"/", 6)+"h")
	}
	fill := func(file string) {
		if os.MkdirAll(filepath.Dir(file), 0o700) != nil {
			return
		}
		body := one("", "{}\n", "{}\nhalf", "half", "\x00\x00\n", `{"type":"session_meta","payload":{"id":"`+chatA+`"}}`+"\n", strings.Repeat("{}\n", 1+r.IntN(200000)))
		if os.WriteFile(file, []byte(body), 0o600) != nil {
			return
		}
		switch r.IntN(8) {
		case 0:
			_ = os.Truncate(file, []int64{limit - 1, limit, limit + 1, 1 << 40, 1 << 62}[r.IntN(5)])
		case 1:
			_ = os.Remove(file)
			_ = os.Symlink(home, file)
		case 2:
			_ = os.Chtimes(file, time.Unix(r.Int64N(1<<34)-1<<33, 0), time.Unix(r.Int64N(1<<34)-1<<33, 0))
		}
	}
	// What can belong to a chat comes from the recorded homes, with any name below it.
	for _, chat := range []string{chatA, chatB, chatC} {
		fill(filepath.Join(home, kind.main(chat)))
	}
	for range 8 {
		name := one(kind.kept...)
		if i := strings.LastIndex(name, "/"); i > 0 && r.IntN(2) == 0 {
			name = name[:i+1] + odd()
		}
		fill(filepath.Join(home, name))
		fill(filepath.Join(root, odd()))
	}
	if r.IntN(2) == 0 {
		committed(t, root, r, odd)
	}
	open := one("", chatA, "0e000000-0000-4000-8000-00000000000e")
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: kind.kind, Home: home, Workspace: root, Thread: open}, limit)
	if err != nil {
		t.Fatalf("seed %d of %s: nothing was saved: %v", seed, kind.kind, err)
	}
	if open != "" && s.ThreadID == "" && s.Unopened == nil {
		t.Errorf("seed %d: it doesn't say why it can't open the chat", seed)
	}
	if _, err = Inspect(out.Bytes(), limit); err != nil {
		t.Fatalf("seed %d of %s: what it wrote was refused: %v", seed, kind.kind, err)
	}
	saved, err := NewReader(bytes.NewReader(out.Bytes()), limit)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	if err = saved.Restore(t.Context(), kind.kind, filepath.Join(testutil.PrivateDir(t), "session"), ""); err != nil {
		t.Fatalf("seed %d of %s: what it wrote can't be restored: %v", seed, kind.kind, err)
	}
}

// committed makes root a repository whose commit and branches have the names that odd
// gives, colliding ones too, and whose packed-refs Git itself wouldn't write.
func committed(t *testing.T, root string, r *rand.Rand, odd func() string) {
	t.Helper()
	git := func(input string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=a", "-c", "user.email=a@invalid"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--quiet", "--initial-branch=main")
	blob := git("x\n", "hash-object", "-w", "--stdin")
	for range 6 {
		// Git takes any name that has no empty part, ".", ".." or ".git".
		name := strings.Trim(odd(), "/")
		if exec.Command("git", "-C", root, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name).Run() != nil {
			continue
		}
	}
	tree := git("", "write-tree")
	commit := git("", "commit-tree", "-m", "odd", tree)
	refs := []string{"refs/heads/main"}
	for range 4 {
		refs = append(refs, "refs/heads/"+strings.NewReplacer("\n", "", " ", "", "\\", "", "\x1b", "", ":", "").Replace(odd()))
	}
	if r.IntN(2) == 0 {
		refs = append(refs, "refs/heads/zz", "refs/heads/zz/b", "refs/heads/"+strings.Repeat("l", 252))
	}
	packed := "# pack-refs with: peeled\n"
	for _, ref := range refs {
		packed += commit + " " + ref + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "packed-refs"), []byte(packed), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hole(t *testing.T, name string, size int64) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o700), os.WriteFile(name, nil, 0o600), os.Truncate(name, size)); err != nil {
		t.Skipf("this filesystem has no such file: %v", err)
	}
}

// A file counts with the size that it claims, before anything is added up.
func TestClaimedSizesDoNotOverflow(t *testing.T) {
	t.Parallel()
	home, root := testutil.PrivateDir(t), testutil.PrivateDir(t)
	dir := "projects/-w/" + chatA
	put(t, home, dir+".jsonl", "{}\n", chatDate)
	put(t, root, "note.txt", "kept", chatDate)
	for _, name := range []string{"a", "b", "c", "d"} {
		hole(t, filepath.Join(home, dir, "tool-results", name), 1<<62)
		hole(t, filepath.Join(root, name), 1<<62)
	}
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeClaude, Home: home, Workspace: root}, checkpointLimit)
	if err != nil || s.Bytes > checkpointLimit || s.LeftOut == nil || s.LeftOut.Count != 4 || s.Omitted == nil || s.Omitted.Count != 5 {
		t.Fatalf("saved %+v, %+v, %+v, %v", s, s.Omitted, s.LeftOut, err)
	}
	if data := unpacked(t, out.Bytes()); !bytes.Contains(data, []byte("kept")) || !bytes.Contains(data, []byte(chatsDir+dir)) {
		t.Error("it lacks the files beside them")
	}
}

type endless struct {
	read   int64
	onRead func()
}

func (e *endless) Read(data []byte) (int, error) {
	clear(data)
	e.read += int64(len(data))
	if e.onRead != nil {
		e.onRead()
	}
	return len(data), nil
}
func (e *endless) ReadAt(data []byte, _ int64) (int, error) { return e.Read(data) }

// Nothing that is read of an agent's files goes on after the time is over: neither
// the search for a journal's last row nor the writing.
func TestReadingEndsWithItsTime(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := wholeRows(ctx, &endless{}, 1<<62); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the search gave %v", err)
	}
	// The time ends while the file is being copied.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	c := Contents{Harness: harness.NativeCodex, Workspace: smallWorkspace(t), chats: []chatFile{{path: codexChat(chatA), chat: chatA,
		size: 1 << 30, open: func() (io.ReadCloser, error) { return io.NopCloser(&endless{onRead: cancel}), nil }}}}
	if _, err := c.writeTar(ctx, io.Discard, 1<<31); !errors.Is(err, context.Canceled) {
		t.Errorf("the writing gave %v", err)
	}
}

// Once the time to choose is over, what was chosen is kept and the rest is named.
func TestChatsWithNoTimeLeftAreNamed(t *testing.T) {
	t.Parallel()
	home := testutil.PrivateDir(t)
	for _, chat := range []string{chatA, chatB} {
		put(t, home, codexChat(chat), "{}\n", chatDate)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	h, _ := harness.Managed(harness.NativeCodex)
	over, cancel := context.WithCancel(t.Context())
	cancel()
	left := &LeftOut{}
	if files, err := readChats(over, root.FS(), Contents{}, h.Chats, 1<<20, left); err != nil || len(files) != 0 || left.Count == 0 ||
		left.Listed[0].Reason != leftNoTime {
		t.Errorf("chose %v, %+v, %v", files, left, err)
	}
	// Also when an earlier try did not live through the other chats.
	left = &LeftOut{}
	files, err := readChats(t.Context(), root.FS(), Contents{OnlyOpen: leftFailed, Open: Open{ThreadID: chatB}}, h.Chats, 1<<20, left)
	if err != nil || len(files) != 1 || files[0].chat != chatB || left.Count != 1 || left.Listed[0].Chat != chatA {
		t.Errorf("chose %v, %+v, %v", files, left, err)
	}
	// And beyond the number of names that are looked at.
	left = &LeftOut{}
	if files, err := listChats(t.Context(), root.FS(), Contents{}, h.Chats, 1, left); err != nil || len(files) != 0 || left.Count != 1 ||
		left.Listed[0].Reason != leftTooMany {
		t.Errorf("listed %v, %+v, %v", files, left, err)
	}
}

// Each chat's first row is read once, however many chats go on from one another.
func TestAChainOfForksIsReadOnce(t *testing.T) {
	t.Parallel()
	const n = 500
	id := func(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", i) }
	reads := 0
	files := make([]chatFile, n)
	for i := range files {
		row := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"history_base":{"thread_id":%q}}}`+"\n", id(i), id(i+1))
		files[i] = chatFile{path: codexChat(id(i)), chat: id(i), size: int64(len(row)), written: chatDate.Add(-time.Duration(i) * time.Second),
			open: func() (io.ReadCloser, error) { reads++; return io.NopCloser(strings.NewReader(row)), nil }}
	}
	h, _ := harness.Managed(harness.NativeCodex)
	left := &LeftOut{}
	size := files[0].size
	chosen := choose(t.Context(), files, h.Chats, "", 10*size, left)
	if reads > n || len(chosen) != 10 || left.Count != n-10 {
		t.Errorf("%d reads, %d chosen, %d left out", reads, len(chosen), left.Count)
	}
}

// The rules that a writer and a reader share.
func TestChatRules(t *testing.T) {
	t.Parallel()
	h, _ := harness.Managed(harness.NativeCopilot)
	in := "session-state/" + chatA + "/files/"
	rules := newChatRules(h.Chats)
	for _, step := range []struct {
		name string
		size int64
		want string
	}{
		{in + "README.md", 1, ""}, {in + "readme.md", 1, ""}, {in + "README.md", 1, leftName},
		{in + "caf\u00e9", 1, ""}, {in + "cafe\u0301", 1, ""},
		{in + "a", 1, ""}, {in + "a/b", 1, leftName}, {in + "c/d", 1, ""}, {in + "c", 1, leftName},
		{in + "large", 11, leftTooLarge}, {in + "negative", -1, leftTooLarge},
		{in + strings.Repeat("l", 1024), 1, leftName}, {"session-state/" + chatA + "/config.json", 1, leftName},
	} {
		if got := rules.accept(step.name, step.size, 10); got != step.want {
			t.Errorf("%s of %d bytes: %q, want %q", step.name, step.size, got, step.want)
		}
	}
	for i := len(rules.files); i < maxChatFiles; i++ {
		rules.files[fmt.Sprint(i)] = true
	}
	if got := rules.accept(in+"last", 1, 10); got != leftTooMany {
		t.Errorf("one more than the most: %q", got)
	}
}

// A chat file whose path is too long is named.
func TestAPathThatIsTooLongIsNamed(t *testing.T) {
	t.Parallel()
	home := testutil.PrivateDir(t)
	main := "session-state/" + chatA + "/events.jsonl"
	put(t, home, main, "{}\n", chatDate)
	// The path from the root of the filesystem can be too long for it.
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	long := "session-state/" + chatA + "/files" + strings.Repeat("/"+strings.Repeat("d", 200), 5)
	if err = root.MkdirAll(long, 0o700); err != nil {
		t.Skip(err)
	}
	if err = root.WriteFile(long+"/x", []byte("x"), 0o600); err != nil {
		t.Skip(err)
	}
	s, err := Write(t.Context(), io.Discard, Contents{Harness: harness.NativeCopilot, Workspace: smallWorkspace(t), Home: home}, checkpointLimit)
	if err != nil || s.LeftOut == nil || s.LeftOut.Listed[0].Reason != leftLongName || s.LeftOut.Listed[0].Chat != chatA {
		t.Errorf("left out %+v, %v", s.LeftOut, err)
	}
}

// A restore is of the agent and the file that it was asked for.
func TestRestoreChecksWhatItWasAskedFor(t *testing.T) {
	t.Parallel()
	archive := codexArchive(t, smallWorkspace(t), testutil.PrivateDir(t))
	for name, want := range map[string]struct {
		kind   harness.NativeKind
		digest string
	}{"another agent": {harness.NativeClaude, ""}, "another file": {harness.NativeCodex, strings.Repeat("0", 64)}} {
		r, err := NewReader(bytes.NewReader(archive), checkpointLimit)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(testutil.PrivateDir(t), "session")
		err = r.Restore(t.Context(), want.kind, target, want.digest)
		r.Close()
		if _, statErr := os.Lstat(target); !errors.Is(err, errInvalid) || !os.IsNotExist(statErr) {
			t.Errorf("%s: %v, %v", name, err, statErr)
		}
	}
}

// A small file can't make the reader use more memory or time than its limits say.
func TestReaderBoundsWhatItUnpacks(t *testing.T) {
	t.Parallel()
	good := entriesOf(t, codexArchive(t, smallWorkspace(t), testutil.PrivateDir(t)))
	plain, err := zstd.NewReader(bytes.NewReader(pack(t, good, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	rest := &endless{}
	r, err := newReader(io.MultiReader(plain, rest), func() {}, newDigested(bytes.NewReader(nil)), checkpointLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Check(); err == nil || rest.read > 2*maxOverhead {
		t.Errorf("read %d bytes after the end: %v", rest.read, err)
	}
	var wide bytes.Buffer
	z, err := zstd.NewWriter(&wide, zstd.WithWindowSize(4*archiveWindow))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = z.Write(make([]byte, 5*archiveWindow)); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = NewReader(bytes.NewReader(wide.Bytes()), checkpointLimit); !errors.Is(err, zstd.ErrWindowSizeExceeded) {
		t.Errorf("a window of 32 MiB: %v", err)
	}
}

// Lists that a helper never writes are refused.
func TestReaderChecksTheSummary(t *testing.T) {
	t.Parallel()
	good := entriesOf(t, codexArchive(t, smallWorkspace(t), testutil.PrivateDir(t)))
	file := `{"path":"a","bytes":1,"reason":"b"}`
	for name, with := range map[string]string{
		"left out -1":                `"leftOut":{"count":-1},`,
		"fewer than it lists":        `"leftOut":{"count":1,"listed":[` + file + `,` + file + `]},`,
		"a list of 21":               `"leftOut":{"count":99,"listed":[` + strings.Repeat(file+",", 20) + file + `]},`,
		"a control character":        `"leftOut":{"count":1,"listed":[{"path":"\u001b[2J","bytes":1,"reason":"b"}]},`,
		"a long title":               `"leftOut":{"count":1,"listed":[{"title":"` + strings.Repeat("t", 999) + `","path":"a","bytes":1,"reason":"b"}]},`,
		"omitted -7":                 `"omitted":{"count":-7},`,
		"a control character in one": `"omitted":{"count":1,"listed":[{"path":"\u001b[2J","reason":"b"}]},`,
		"a turn of 1 KiB":            `"turnId":"` + strings.Repeat("t", 1024) + `",`,
		"a turn that clears":         `"turnId":"\u001b[2J",`,
		"an answer of 33 KiB":        `"finalText":"` + strings.Repeat("a", 33<<10) + `",`,
	} {
		changed := slices.Clone(good)
		changed[0].body = strings.Replace(changed[0].body, `"version":3,`, `"version":3,`+with, 1)
		if _, err := Inspect(pack(t, changed, nil), checkpointLimit); !errors.Is(err, errInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A turn's ID is the agent's, of any length.
func TestALongTurnIDIsCut(t *testing.T) {
	t.Parallel()
	home, root, turn := testutil.PrivateDir(t), testutil.PrivateDir(t), strings.Repeat("t", 2<<20)
	put(t, home, codexChat(chatA), `{"type":"session_meta","payload":{"id":"`+chatA+`","cli_version":"0.178.0","cwd":"`+root+`"}}`+"\n"+
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"`+turn+`"}}`+"\n"+
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"`+turn+`"}}`+"\n", chatDate)
	var out bytes.Buffer
	s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA}, 4*checkpointLimit)
	if err == nil {
		_, err = Inspect(out.Bytes(), 4*checkpointLimit)
	}
	if err != nil || s.ThreadID != chatA || len(s.TurnID) > maxTurn {
		t.Errorf("chat %q, a turn of %d bytes, %v", s.ThreadID, len(s.TurnID), err)
	}
}

// The host takes only an answer about the visit that it asked for, and one that it
// can't read does not give the visit up.
func TestTheHostChecksTheHelpersAnswer(t *testing.T) {
	t.Parallel()
	archive := func(change func(*Summary)) []byte {
		e := entriesOf(t, codexArchive(t, smallWorkspace(t), testutil.PrivateDir(t)))
		r, err := NewReader(bytes.NewReader(pack(t, e, nil)), checkpointLimit)
		if err != nil {
			t.Fatal(err)
		}
		s := r.Summary
		r.Close()
		change(&s)
		e[0].body = mustJSON(t, s)
		return pack(t, e, nil)
	}
	ask := Selection{Harness: harness.NativeCodex, Thread: chatA}
	for name, test := range map[string]struct {
		answer        []byte
		ask           Selection
		saves, refuse bool
	}{
		"as asked":         {archive(func(*Summary) {}), ask, true, false},
		"another agent":    {archive(func(*Summary) {}), Selection{Harness: harness.NativeClaude, Thread: chatA}, false, false},
		"another chat":     {archive(func(*Summary) {}), Selection{Harness: harness.NativeCodex, Thread: chatC}, false, false},
		"a task cut short": {archive(func(s *Summary) { s.TurnID, s.Interrupted = "t", true }), Selection{Harness: harness.NativeCodex, Thread: chatA, Proven: true}, false, true},
		"half of it":       {archive(func(*Summary) {})[:200], ask, false, false},
		"nothing":          {nil, ask, false, false},
	} {
		h := Helper{Failed: func(error) bool { return false }, Run: answering(func([]string, []byte) ([]byte, error) { return test.answer, nil })}
		_, err := h.Capture(test.ask, checkpointLimit)
		if (err == nil) != test.saves || errors.Is(err, ErrStateRefused) != test.refuse {
			t.Errorf("%s: %v", name, err)
		}
	}
	digest := strings.Repeat("0", 64)
	for name, answer := range map[string]Acknowledgement{"": {harness.NativeCodex, chatA, digest}, "agent": {harness.NativeClaude, chatA, digest},
		"chat": {harness.NativeCodex, chatB, digest}, "digest": {harness.NativeCodex, chatA, strings.Repeat("1", 64)}} {
		h := Helper{Failed: func(error) bool { return false }, Run: answering(func([]string, []byte) ([]byte, error) { return []byte(mustJSON(t, answer)), nil })}
		if err := h.Prepare(harness.NativeCodex, chatA, digest, nil, checkpointLimit); (err == nil) != (name == "") {
			t.Errorf("a restore of another %q: %v", name, err)
		}
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// answering answers the question of which release the helper is as this release's
// helper does, and leaves the rest to run.
func answering(run func([]string, []byte) ([]byte, error)) func([]string, []byte) ([]byte, error) {
	return func(args []string, input []byte) ([]byte, error) {
		if args[0] == VersionCommand {
			return []byte(strconv.Itoa(FormatVersion) + "\n"), nil
		}
		return run(args, input)
	}
}
