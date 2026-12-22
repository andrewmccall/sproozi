// Package interrupted is the stopped sandbox of a visit its deadline
// interrupted while a tool ran, for every managed harness: its native home,
// its changed workspace and the checkpoint helper's captures of both.
package interrupted

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	// Thread is the conversation, and Answer the text of its first turn, the
	// only one that completed.
	Thread = "01a126e8-288d-7350-9b52-627e16048343"
	Answer = "First answer."
	// File changed in the turn the deadline interrupted.
	File = "work.txt"

	maxBytes = 8 << 20
)

// journals holds each managed kind's conversation: the rows of a completed
// turn, and those of one with a running tool. Codex's began from an app, so it
// lacks the approved instructions.
var journals = map[harness.NativeKind]func(dir string) (path, first, second string){
	harness.NativeCodex: func(_ string) (string, string, string) {
		return "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + Thread + ".jsonl",
			`{"type":"session_meta","payload":{"id":"` + Thread + `","cli_version":"0.178.0","cwd":"/workspace/session/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"An app's own instructions."}]}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"first"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"first","last_agent_message":"` + Answer + `"}}
`, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"second"}}
{"type":"response_item","payload":{"type":"function_call","call_id":"running"}}
`
	},
	harness.NativeClaude: func(dir string) (string, string, string) {
		path, err := harness.ClaudeProjectPath(dir, Thread)
		if err != nil {
			panic(err)
		}
		row := func(id, kind, content string) string {
			return `{"type":"` + kind + `","sessionId":"` + Thread + `","uuid":"` + id + `-1234-1234-1234-123456789abc","message":{"id":"` +
				id + `","role":"` + kind + `","content":` + content + `}}` + "\n"
		}
		return path, row("00000001", "user", `"first"`) +
				row("00000002", "assistant", `[{"type":"text","text":"`+Answer+`"}]`) +
				`{"type":"system","subtype":"turn_duration"}` + "\n",
			row("00000003", "user", `"second"`) +
				row("00000004", "assistant", `[{"type":"tool_use","id":"running"}]`)
	},
	harness.NativeCopilot: func(string) (string, string, string) {
		return "session-state/" + Thread + "/events.jsonl",
			`{"type":"session.start","id":"1","data":{"sessionId":"` + Thread + `"}}
{"type":"user.message","id":"2","data":{"content":"first"}}
{"type":"assistant.turn_start","id":"3","data":{"turnId":"0"}}
{"type":"assistant.message","id":"4","data":{"content":"` + Answer + `","toolRequests":[]}}
{"type":"assistant.turn_end","id":"5","data":{"turnId":"0"}}
`, `{"type":"user.message","id":"6","data":{"content":"second"}}
{"type":"assistant.turn_start","id":"7","data":{"turnId":"1"}}
{"type":"assistant.message","id":"8","data":{"content":"","toolRequests":[{"toolCallId":"running"}]}}
{"type":"tool.execution_start","id":"9","data":{"toolCallId":"running"}}
`
	},
}

// Sandbox is the stopped sandbox.
type Sandbox struct {
	Kind harness.NativeKind
	// Home is the native home, Workspace the changed Git workspace and
	// Journal the conversation's file.
	Home, Workspace, Journal string
	// Start is the checkpoint of the visit's first turn, with the workspace as
	// it was then.
	Start []byte
	// path is the journal's place in Home; completed and cut are the rows of
	// its two turns.
	path, completed, cut string
	// captures holds what each command returned: the sandbox is stopped, so a
	// repeated one finds the same.
	mu       sync.Mutex
	captures map[string]captured
	// Older: the helper is an earlier release's, which saves only a conversation
	// whose last turn ended.
	Older bool
	// Operations are the captures asked for.
	Operations []string
}

type captured struct {
	data []byte
	err  error
}

// New builds the sandbox of kind.
func New(t *testing.T, kind harness.NativeKind) *Sandbox {
	t.Helper()
	build, ok := journals[kind]
	if !ok {
		t.Fatalf("managed harness %q has no interrupted conversation; a session of every managed harness keeps its work "+
			"at its deadline, so add one to journals in internal/testutil/interrupted", kind)
	}
	s := &Sandbox{Kind: kind, Home: testutil.PrivateDir(t), Workspace: testutil.PrivateDir(t),
		captures: map[string]captured{}}
	files, err := repository(t)
	if err == nil {
		err = os.CopyFS(s.Workspace, files)
	}
	if err != nil {
		t.Fatal(err)
	}
	path, first, second := build(s.Workspace)
	s.Journal = filepath.Join(s.Home, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(s.Journal), 0o700); err != nil {
		t.Fatal(err)
	}
	s.path, s.completed, s.cut = path, first, second
	s.Rewrite(t, first)
	start, _ := starts.LoadOrStore(kind, sync.OnceValues(func() ([]byte, error) {
		return s.save(t.Context(), checkpoint.Selection{Thread: Thread, Proven: true})
	}))
	data, err := start.(func() ([]byte, error))()
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	s.Start = slices.Clone(data)
	s.Rewrite(t, first+second)
	s.Write(t, "after")
	return s
}

// Rewrite replaces the conversation's file.
func (s *Sandbox) Rewrite(t *testing.T, rows string) {
	t.Helper()
	clear(s.captures)
	if err := os.WriteFile(s.Journal, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Write changes File.
func (s *Sandbox) Write(t *testing.T, text string) {
	t.Helper()
	clear(s.captures)
	if err := os.WriteFile(filepath.Join(s.Workspace, File), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// starts holds the checkpoint of the first turn by harness,
// repositories the workspace before it. Every sandbox begins with the same ones,
// so each is made once for a test binary: they take most of a test's Git commands.
var starts, repositories sync.Map

// repository is the Git workspace every visit starts from.
func repository(t *testing.T) (fstest.MapFS, error) {
	t.Helper()
	found, _ := repositories.LoadOrStore("", sync.OnceValues(func() (fstest.MapFS, error) {
		dir, home := testutil.PrivateDir(t), testutil.PrivateDir(t)
		if err := os.WriteFile(filepath.Join(dir, File), []byte("before"), 0o600); err != nil {
			return nil, err
		}
		for _, args := range [][]string{{"init", "--quiet", "--template=", "-b", "main"}, {"add", "."},
			{"commit", "--quiet", "-m", "Fixture"}} {
			c := exec.Command("git", args...)
			c.Dir = dir
			c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture",
				"GIT_COMMITTER_EMAIL=fixture@invalid"}
			c.Env = append(c.Env, testutil.GitQuietEnv()...)
			if out, err := c.CombinedOutput(); err != nil {
				return nil, fmt.Errorf("git: %w %s", err, out)
			}
		}
		files, from := fstest.MapFS{}, os.DirFS(dir)
		return files, fs.WalkDir(from, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				files[path] = &fstest.MapFile{Mode: fs.ModeDir | 0o700}
				return err
			}
			data, err := fs.ReadFile(from, path)
			files[path] = &fstest.MapFile{Data: data, Mode: 0o600}
			return err
		})
	}))
	return found.(func() (fstest.MapFS, error))()
}

// ErrOlder is the failure of a command an older helper does not know.
var ErrOlder = errors.New("unsupported checkpoint operation")

// Capture answers the helper's capture command args, which start with its
// name, over the sandbox as it is.
func (s *Sandbox) Capture(ctx context.Context, args []string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if args[0] == checkpoint.VersionCommand {
		// Asked before anything else; an earlier release's helper doesn't know it.
		if s.Older {
			return nil, ErrOlder
		}
		return []byte(strconv.Itoa(checkpoint.FormatVersion) + "\n"), nil
	}
	s.Operations = append(s.Operations, args[0])
	key := strings.Join(args, "\n")
	if i := slices.Index(args, "--timeout"); i >= 0 {
		// How long it may take changes nothing of what it finds.
		key = strings.Join(slices.Delete(slices.Clone(args), i, i+2), "\n")
	}
	found, ok := s.captures[key]
	if !ok {
		found.data, found.err = s.capture(ctx, args)
		if found.err != nil && !errors.Is(found.err, checkpoint.ErrStateRefused) && !errors.Is(found.err, ErrOlder) {
			// The machine's failure, not the sandbox's, so a repeat may differ.
			return nil, fmt.Errorf("%s: %w", args[0], found.err)
		}
		s.captures[key] = found
	}
	return found.data, found.err
}

func (s *Sandbox) capture(ctx context.Context, args []string) ([]byte, error) {
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	switch args[0] {
	case checkpoint.CaptureCommand:
		if s.Older {
			return nil, ErrOlder
		}
		return s.save(ctx, checkpoint.Selection{Thread: flag("--thread"), Proven: slices.Contains(args, "--proven"), Newest: slices.Contains(args, "--newest")})
	case "capture-stopped":
		if !s.Older {
			return nil, errors.New("a current helper has no such command")
		}
		return s.save(ctx, checkpoint.Selection{Thread: flag("--thread"), Proven: true})
	}
	return nil, fmt.Errorf("unexpected capture command %q", args[0])
}

// save captures the sandbox as it is.
func (s *Sandbox) save(ctx context.Context, take checkpoint.Selection) ([]byte, error) {
	take.Harness, take.Home, take.Workspace = s.Kind, s.Home, s.Workspace
	var out bytes.Buffer
	_, err := checkpoint.Capture(ctx, &out, take, maxBytes)
	return out.Bytes(), err
}

// CheckFile checks that a saved session holds want in File.
func CheckFile(t *testing.T, data []byte, want string) {
	t.Helper()
	if got := text(t, data); got != want {
		t.Fatalf("%s = %q, want %q", File, got, want)
	}
}

// CheckCheckpoint checks a checkpoint's conversation, its changed file and whether
// it records an interrupted turn.
func CheckCheckpoint(t *testing.T, data []byte, file string, unfinished bool) {
	t.Helper()
	meta, err := checkpoint.Inspect(data, maxBytes)
	if err != nil || meta.ThreadID != Thread || meta.Interrupted != unfinished {
		t.Fatalf("checkpoint %+v, want thread %s, interrupted %v: %v", meta, Thread, unfinished, err)
	}
	CheckFile(t, data, file)
}
