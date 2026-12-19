// Package interrupted is the stopped sandbox of a visit its deadline
// interrupted while a tool ran, for every managed harness: its native home,
// its changed workspace and the checkpoint helper's captures of both.
package interrupted

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

// journals holds each managed kind's conversation: a completed turn, then one
// with a running tool.
var journals = map[harness.NativeKind]func(dir, instructions string) (path, rows string){
	harness.NativeCodex: func(_, instructions string) (string, string) {
		return "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + Thread + ".jsonl",
			`{"type":"session_meta","payload":{"id":"` + Thread + `","cli_version":"0.178.0","cwd":"/workspace/session/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + instructions + `"}]}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"first"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"first","last_agent_message":"` + Answer + `"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"second"}}
{"type":"response_item","payload":{"type":"function_call","call_id":"running"}}
`
	},
	harness.NativeClaude: func(dir, _ string) (string, string) {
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
			`{"type":"system","subtype":"turn_duration"}` + "\n" +
			row("00000003", "user", `"second"`) +
			row("00000004", "assistant", `[{"type":"tool_use","id":"running"}]`)
	},
	harness.NativeCopilot: func(string, string) (string, string) {
		return "session-state/" + Thread + "/events.jsonl",
			`{"type":"session.start","id":"1","data":{"sessionId":"` + Thread + `"}}
{"type":"user.message","id":"2","data":{"content":"first"}}
{"type":"assistant.turn_start","id":"3","data":{"turnId":"0"}}
{"type":"assistant.message","id":"4","data":{"content":"` + Answer + `","toolRequests":[]}}
{"type":"assistant.turn_end","id":"5","data":{"turnId":"0"}}
{"type":"user.message","id":"6","data":{"content":"second"}}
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
	// Older: the helper predates the interrupted and files-only captures.
	Older bool
	// Operations are the captures asked for.
	Operations []string
}

// New builds the sandbox of kind, whose instructions were approved.
func New(t *testing.T, kind harness.NativeKind, instructions string) *Sandbox {
	t.Helper()
	build, ok := journals[kind]
	if !ok {
		t.Fatalf("managed harness %q has no interrupted conversation; a session of every managed harness keeps its work "+
			"at its deadline, so add one to journals in internal/testutil/interrupted", kind)
	}
	s := &Sandbox{Kind: kind, Home: testutil.PrivateDir(t), Workspace: testutil.PrivateDir(t)}
	s.git(t, "init", "--quiet", "--template=", "-b", "main")
	s.Write(t, "before")
	s.git(t, "add", ".")
	s.git(t, "commit", "--quiet", "-m", "Fixture")
	path, rows := build(s.Workspace, instructions)
	s.Journal = filepath.Join(s.Home, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(s.Journal), 0o700); err != nil {
		t.Fatal(err)
	}
	s.Rewrite(t, s.firstTurn(rows))
	var err error
	if s.Start, _, err = checkpoint.CaptureStopped(t.Context(), kind, s.Home, s.Workspace, Thread, nil, maxBytes); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	s.Rewrite(t, rows)
	s.Write(t, "after")
	return s
}

// firstTurn is the part of rows before the interrupted turn.
func (s *Sandbox) firstTurn(rows string) string {
	cut := map[harness.NativeKind]string{harness.NativeCodex: `{"type":"event_msg","payload":{"type":"task_started","turn_id":"second"`,
		harness.NativeClaude: `{"type":"user","sessionId":"` + Thread + `","uuid":"00000003`, harness.NativeCopilot: `{"type":"user.message","id":"6"`}
	return rows[:strings.Index(rows, cut[s.Kind])]
}

// Rewrite replaces the conversation's file.
func (s *Sandbox) Rewrite(t *testing.T, rows string) {
	t.Helper()
	if err := os.WriteFile(s.Journal, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Write changes File.
func (s *Sandbox) Write(t *testing.T, text string) {
	t.Helper()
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
	s.Operations = append(s.Operations, args[0])
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	switch {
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

// CheckFile checks that a captured workspace holds File as text.
func CheckFile(t *testing.T, files []byte, text string) {
	t.Helper()
	target := filepath.Join(testutil.PrivateDir(t), "workspace")
	if err := workspace.Restore(t.Context(), files, target, maxBytes); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(target, File)); err != nil || string(got) != text {
		t.Fatalf("%s = %q, want %q: %v", File, got, text, err)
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
