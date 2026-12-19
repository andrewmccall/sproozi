// Package interrupted is the stopped sandbox of a visit its deadline
// interrupted while a tool ran, for every managed harness: its native home,
// its changed workspace and the checkpoint helper's captures of both.
package interrupted

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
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
// turn, and those of one with a running tool.
var journals = map[harness.NativeKind]func(dir, instructions string) (path, first, second string){
	harness.NativeCodex: func(_, instructions string) (string, string, string) {
		return "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + Thread + ".jsonl",
			`{"type":"session_meta","payload":{"id":"` + Thread + `","cli_version":"0.178.0","cwd":"/workspace/session/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + instructions + `"}]}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"first"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"first","last_agent_message":"` + Answer + `"}}
`, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"second"}}
{"type":"response_item","payload":{"type":"function_call","call_id":"running"}}
`
	},
	harness.NativeClaude: func(dir, _ string) (string, string, string) {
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
	harness.NativeCopilot: func(string, string) (string, string, string) {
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
	// repeated one finds the same. texts is what File holds in each workspace.
	mu       sync.Mutex
	captures map[string]captured
	texts    map[[sha256.Size]byte]string
	// Older: the helper predates the interrupted and files-only captures.
	Older bool
	// NoSpace: no capture has room for its copy of Git's objects.
	NoSpace bool
	// Operations are the captures asked for.
	Operations []string
}

type captured struct {
	data []byte
	err  error
}

// New builds the sandbox of kind, whose instructions were approved.
func New(t *testing.T, kind harness.NativeKind, instructions string) *Sandbox {
	t.Helper()
	build, ok := journals[kind]
	if !ok {
		t.Fatalf("managed harness %q has no interrupted conversation; a session of every managed harness keeps its work "+
			"at its deadline, so add one to journals in internal/testutil/interrupted", kind)
	}
	s := &Sandbox{Kind: kind, Home: testutil.PrivateDir(t), Workspace: testutil.PrivateDir(t),
		captures: map[string]captured{}, texts: map[[sha256.Size]byte]string{}}
	s.git(t, "init", "--quiet", "--template=", "-b", "main")
	s.Write(t, "before")
	s.git(t, "add", ".")
	s.git(t, "commit", "--quiet", "-m", "Fixture")
	path, first, second := build(s.Workspace, instructions)
	s.Journal = filepath.Join(s.Home, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(s.Journal), 0o700); err != nil {
		t.Fatal(err)
	}
	s.path, s.completed, s.cut = path, first, second
	s.Rewrite(t, first)
	var err error
	if s.Start, _, err = checkpoint.CaptureStopped(t.Context(), kind, s.Home, s.Workspace, Thread, nil, maxBytes); err != nil {
		t.Fatalf("first turn: %v", err)
	}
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

func (s *Sandbox) git(t *testing.T, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = s.Workspace
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.Home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid"}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
}

// ErrOlder is the failure of a command an older helper does not know.
var ErrOlder = errors.New("unsupported checkpoint operation")

// Capture answers the helper's capture command args, which start with its
// name, over the sandbox as it is.
func (s *Sandbox) Capture(ctx context.Context, args []string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Operations = append(s.Operations, args[0])
	key := strings.Join(args, "\n")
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
	switch {
	case s.NoSpace:
		return nil, checkpoint.RefuseState(workspace.ErrNoRoom)
	case args[0] == "capture-stopped":
	case s.Older:
		return nil, ErrOlder
	case args[0] == "capture-files":
		return checkpoint.CaptureFiles(ctx, s.Workspace, nil, maxBytes)
	case flag("--unended-turn") == "":
		return nil, errors.New("no unended turn named")
	}
	data, _, err := checkpoint.CaptureInterrupted(ctx, s.Kind, s.Home, s.Workspace, flag("--thread"),
		harness.UnendedTurn(flag("--unended-turn")), nil, maxBytes)
	return data, err
}

// CheckFile checks that a captured workspace holds want in File.
func CheckFile(t *testing.T, files []byte, want string) {
	t.Helper()
	if got := text(t, files); got != want {
		t.Fatalf("%s = %q, want %q", File, got, want)
	}
}

// CheckCheckpoint checks a checkpoint's changed file, its last completed
// answer and whether it records an interrupted turn.
func CheckCheckpoint(t *testing.T, data []byte, file string, unfinished bool) {
	t.Helper()
	meta, err := checkpoint.Inspect(data, maxBytes)
	if err != nil || meta.ThreadID != Thread || meta.Interrupted != unfinished {
		t.Fatalf("checkpoint %+v, want thread %s, interrupted %v: %v", meta, Thread, unfinished, err)
	}
	if text, _, err := checkpoint.FinalText(data, maxBytes); err != nil || text != Answer {
		t.Fatalf("final text %q, want the completed turn's %q: %v", text, Answer, err)
	}
	files, _, err := checkpoint.Workspace(data, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	CheckFile(t, files, file)
}
