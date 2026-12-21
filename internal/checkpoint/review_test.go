package checkpoint

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// An agent that removed or replaced its home has no chats, and its files are saved.
func TestAHomeThatIsGoneHoldsNoChats(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(string) error{
		"removed":                    os.RemoveAll,
		"a file":                     func(home string) error { return firstErr(os.RemoveAll(home), os.WriteFile(home, nil, 0o600)) },
		"a link":                     func(home string) error { return firstErr(os.RemoveAll(home), os.Symlink("/", home)) },
		"closed to its owner":        func(home string) error { return os.Chmod(home, 0o000) },
		"with a chat closed to them": func(home string) error { return os.Chmod(filepath.Join(home, "sessions"), 0o000) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
			put(t, home, codexChat(chatA), "{}\n", chatDate)
			put(t, root, "note.txt", "kept", chatDate)
			if err := change(home); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(home, 0o700); _ = os.Chmod(filepath.Join(home, "sessions"), 0o700) })
			var out bytes.Buffer
			s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA}, checkpointLimit)
			if err != nil || !bytes.Contains(unpacked(t, out.Bytes()), []byte("kept")) {
				t.Fatalf("saved %+v, %v", s, err)
			}
			if name == "with a chat closed to them" || name == "closed to its owner" {
				if !bytes.Contains(unpacked(t, out.Bytes()), []byte(chatsDir+codexChat(chatA))) {
					t.Errorf("its owner's chat wasn't saved: %+v %+v", s.Unopened, s.LeftOut)
				}
				// A stop that fails after this changes nothing in the session.
				closed := map[bool]string{true: home, false: filepath.Join(home, "sessions")}[name == "closed to its owner"]
				if info, err := os.Lstat(closed); err != nil || info.Mode().Perm() != 0 {
					t.Errorf("%s was left open: %v", closed, err)
				}
			}
		})
	}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// faultFS fails one access to one path of fsys.
type faultFS struct {
	fsys     fs.FS
	op, path string
}

func (f faultFS) fail(op, name string) error {
	if op == f.op && name == f.path {
		return &fs.PathError{Op: op, Path: name, Err: syscall.EIO}
	}
	return nil
}

func (f faultFS) Open(name string) (fs.File, error) {
	if err := f.fail("open", name); err != nil {
		return nil, err
	}
	file, err := f.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	return faultFile{file, f, name}, nil
}

type faultFile struct {
	fs.File
	fsys faultFS
	name string
}

func (f faultFile) Stat() (fs.FileInfo, error) {
	if err := f.fsys.fail("stat", f.name); err != nil {
		return nil, err
	}
	return f.File.Stat()
}

func (f faultFile) Read(data []byte) (int, error) {
	if err := f.fsys.fail("read", f.name); err != nil {
		return 0, err
	}
	return f.File.Read(data)
}

func (f faultFile) ReadAt(data []byte, at int64) (int, error) {
	if err := f.fsys.fail("read", f.name); err != nil {
		return 0, err
	}
	return f.File.(io.ReaderAt).ReadAt(data, at)
}

func (f faultFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if err := f.fsys.fail("readdir", f.name); err != nil {
		return nil, err
	}
	return f.File.(fs.ReadDirFile).ReadDir(n)
}

// An error at any access to one file or folder of a chat leaves out what it holds,
// named with its chat, and costs the other chats nothing.
func TestAnErrorAboutOneChatPathIsANamedOmission(t *testing.T) {
	t.Parallel()
	results := "projects/p/" + chatA + "/tool-results"
	for _, path := range []string{chatHomes[1].main(chatA), chatHomes[1].main(chatB), results, results + "/a"} {
		for _, op := range []string{"open", "stat", "read", "readdir"} {
			t.Run(path+" "+op, func(t *testing.T) {
				t.Parallel()
				home := testutil.PrivateDir(t)
				for _, chat := range []string{chatA, chatB} {
					put(t, home, chatHomes[1].main(chat), `{"type":"user","sessionId":"`+chat+`"}`+"\n", chatDate)
				}
				put(t, home, results+"/a", "x", chatDate)
				var out bytes.Buffer
				c := Contents{Harness: harness.NativeClaude, Workspace: smallWorkspace(t), Home: home, files: faultFS{os.DirFS(home), op, path}}
				s, err := Write(t.Context(), &out, c, checkpointLimit)
				if unread := Unread(err); unread != "" {
					// Found once writing began: the helper notes it, and the next try leaves it out.
					if unread != chatsDir+path {
						t.Fatalf("%q was named for %q", unread, path)
					}
					out.Reset()
					c.Workspace, c.Skip = smallWorkspace(t), []string{path}
					s, err = Write(t.Context(), &out, c, checkpointLimit)
				}
				if err != nil {
					t.Fatalf("the save failed: %v", err)
				}
				data := unpacked(t, out.Bytes())
				for _, kept := range []string{chatHomes[1].main(chatA), chatHomes[1].main(chatB), results + "/a"} {
					if strings.HasPrefix(kept, path) {
						continue
					}
					if !bytes.Contains(data, []byte(chatsDir+kept)) && (s.LeftOut == nil || !slices.ContainsFunc(s.LeftOut.Listed, func(f LeftOutFile) bool { return f.Path == kept })) {
						t.Errorf("%s is neither saved nor named: %+v", kept, s.LeftOut)
					}
				}
			})
		}
	}
}

// An open chat that not even its owner can read is named, by every agent, and the
// rest is saved: a resume opens a new chat and says which could not be opened.
func TestAnUnreadableOpenChatIsNamedAndTheRestSaved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	for _, h := range chatHomes {
		t.Run(string(h.kind), func(t *testing.T) {
			home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
			put(t, home, h.main(chatA), "{}\n", chatDate)
			put(t, root, "note.txt", "kept", chatDate)
			chat := filepath.Join(home, filepath.FromSlash(h.main(chatA)))
			if err := os.Chmod(chat, 0); err != nil {
				t.Fatal(err)
			}
			// An immutable file keeps its mode: only macOS lets its owner make one.
			if err := exec.Command("chflags", "uchg", chat).Run(); err != nil {
				_ = os.Chmod(chat, 0o600)
				t.Skip("no immutable files here:", err)
			}
			t.Cleanup(func() { _ = exec.Command("chflags", "nouchg", chat).Run(); _ = os.Chmod(chat, 0o600) })
			var out bytes.Buffer
			s, err := Capture(t.Context(), &out, Selection{Harness: h.kind, Home: home, Workspace: root, Thread: chatA}, checkpointLimit)
			if err != nil || !bytes.Contains(unpacked(t, out.Bytes()), []byte("kept")) {
				t.Fatalf("saved %+v, %v", s, err)
			}
			if s.ThreadID != "" || s.Unopened == nil || s.Unopened.Chat != chatA {
				t.Errorf("opens %q, names %+v", s.ThreadID, s.Unopened)
			}
		})
	}
}

// A link or a pipe in Codex's home, named as a rollout, is named as left out and the
// open chat beside it is saved.
func TestALinkedRolloutIsNamedBesideTheOpenChat(t *testing.T) {
	for name, plant := range map[string]func(string) error{
		"a link": func(path string) error { return os.Symlink("/etc/hosts", path) },
		"a pipe": func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
			put(t, home, codexChat(chatA), `{"type":"session_meta","payload":{"id":"`+chatA+`","cli_version":"0.178.0","cwd":"`+root+
				`","source":"cli"}}`+"\n"+`{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}`+"\n"+
				`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}`+"\n", chatDate)
			put(t, root, "note.txt", "kept", chatDate)
			planted := filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(codexChat(chatB), "T10", "T11")))
			if err := plant(planted); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			s, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root, Thread: chatA}, checkpointLimit)
			if err != nil || s.ThreadID != chatA || !bytes.Contains(unpacked(t, out.Bytes()), []byte("kept")) {
				t.Fatalf("saved %+v %+v %+v, %v", s.Open.Unopened, s.Omitted, s.LeftOut, err)
			}
			if s.LeftOut == nil || !s.LeftOut.Names(filepath.ToSlash(strings.TrimPrefix(planted, home+"/"))) {
				t.Errorf("left out %+v", s.LeftOut)
			}
		})
	}
}

// What a release before 0.4.0 saved holds one chat, whichever its visit had open, and
// says so wherever it is described: its stored bytes tell, so no record need keep it.
func TestAnEarlierReleasesSaveHoldsOneChat(t *testing.T) {
	for _, name := range []string{"codex-version-1.json", "claude-code-version-2.json", "copilot-version-2.json"} {
		old, err := os.ReadFile(filepath.Join(checkpointArtifactDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if meta, err := Inspect(old, 64<<20); err != nil || !meta.OnlyOpen {
			t.Errorf("%s: %+v, %v", name, meta, err)
		}
	}
	home, root := filepath.Join(testutil.PrivateDir(t), "home"), testutil.PrivateDir(t)
	put(t, root, "note.txt", "kept", chatDate)
	var out bytes.Buffer
	if _, err := Capture(t.Context(), &out, Selection{Harness: harness.NativeCodex, Home: home, Workspace: root}, checkpointLimit); err != nil {
		t.Fatal(err)
	}
	if meta, err := Inspect(out.Bytes(), checkpointLimit); err != nil || meta.OnlyOpen {
		t.Errorf("this release's save: %+v, %v", meta, err)
	}
}
