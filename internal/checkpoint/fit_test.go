package checkpoint

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// The check agrees with the capture on both sides of the limit, for a large
// conversation and for a large workspace, in each harness.
func TestCheckAgreesWithTheCapture(t *testing.T) {
	t.Parallel()
	for _, kind := range []harness.NativeKind{harness.NativeCodex, harness.NativeClaude, harness.NativeCopilot} {
		for _, large := range []string{"conversation", "workspace"} {
			t.Run(string(kind)+", large "+large, func(t *testing.T) {
				t.Parallel()
				s := selection(t, kind, large == "conversation")
				data, _, err := CaptureStopped(t.Context(), s.Harness, s.Home, s.Workspace, s.Thread, nil, 64<<20)
				if err != nil {
					t.Fatal(err)
				}
				size := int64(len(data))
				for _, tc := range []struct {
					limit, most int64
					want        Fit
				}{
					{size, size, FitSaves},
					{size - 1, 64 << 20, FitOverLimit},
					{size - 1, size - 1, FitTooLarge},
					{size / 2, size - 1, FitTooLarge},
				} {
					fit, err := Check(t.Context(), s, tc.limit, tc.most)
					_, _, captureErr := CaptureStopped(t.Context(), s.Harness, s.Home, s.Workspace, s.Thread, nil, tc.limit)
					if err != nil || fit != tc.want || (captureErr == nil) != (fit == FitSaves) {
						t.Errorf("limit %d of at most %d for %d bytes: %q %v, capture %v", tc.limit, tc.most, size, fit, err, captureErr)
					}
				}
				// What stands in for it without room for Git's objects.
				if tooLarge(s.estimate(t.Context(), 0, 2*size+1<<20)) || large == "workspace" && !tooLarge(s.estimate(t.Context(), 0, size/2)) {
					t.Error("measured another size")
				}
			})
		}
	}
}

// Room for Git's objects doesn't help work that is too large without them. The
// objects alone never decide that, as a capture may leave some of them out.
func TestWorkTooLargeWithoutGitNeedsNoRoom(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		conversation bool
		limit        int64
		want         bool
	}{
		"conversation":      {true, 512 << 10, true},
		"working files":     {false, 512 << 10, true},
		"only with objects": {false, 1100 << 10, false},
		"neither":           {false, 64 << 20, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := selection(t, harness.NativeCodex, tc.conversation)
			if got := s.tooLargeWithoutGit(t.Context(), tc.limit); got != tc.want {
				t.Errorf("too large: %v", got)
			}
			if name == "only with objects" && !tooLarge(s.estimate(t.Context(), 0, tc.limit)) {
				t.Error("it fits with them too")
			}
		})
	}
}

func TestCheckFindsADamagedConversation(t *testing.T) {
	t.Parallel()
	s := selection(t, harness.NativeCodex, false)
	names, _ := filepath.Glob(filepath.Join(s.Home, "sessions", "*", "*", "*", "*.jsonl"))
	if err := os.Truncate(names[0], 10); err != nil {
		t.Fatal(err)
	}
	if fit, err := Check(t.Context(), s, 1<<20, 64<<20); err != nil || fit != FitDamaged {
		t.Fatalf("%q %v", fit, err)
	}
}

// selection is a session of kind with about 1 MiB in its conversation or its
// workspace.
func selection(t *testing.T, kind harness.NativeKind, conversation bool) Selection {
	t.Helper()
	const thread = "01234567-89ab-cdef-0123-456789abcdef"
	root := testutil.PrivateDir(t)
	s := Selection{Harness: kind, Home: filepath.Join(root, "home"), Workspace: filepath.Join(root, "work"), Thread: thread}
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	noise := make([]byte, 700<<10)
	_, _ = rand.Read(noise)
	filler := ""
	if conversation {
		filler = strings.Repeat(`{"type":"filler","payload":{},"data":{}}`+"\n", 25_000)
		noise = []byte("small\n")
	}
	write(filepath.Join(s.Workspace, "file.bin"), string(noise))
	for _, args := range [][]string{{"init", "-q"}, {"add", "."},
		{"-c", "user.name=a", "-c", "user.email=a@example.invalid", "-c", "maintenance.auto=false", "commit", "-qm", "one"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = s.Workspace
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	fixture := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("../harness/testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// insert puts the filler after the first row, and names the thread.
	insert := func(data []byte, key string) string {
		_, rest, _ := bytes.Cut(data, []byte(`"`+key+`":"`))
		recorded, _, _ := bytes.Cut(rest, []byte(`"`))
		first, after, _ := strings.Cut(strings.ReplaceAll(string(data), string(recorded), thread), "\n")
		return first + "\n" + filler + after
	}
	switch kind {
	case harness.NativeClaude:
		path, err := harness.ClaudeProjectPath(s.Workspace, thread)
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(s.Home, path), insert(fixture("claude-2.1.348-ended/interrupted-then-completed.jsonl"), "sessionId"))
	case harness.NativeCopilot:
		path, err := harness.CopilotEventsPath(thread)
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(s.Home, path), insert(fixture("copilot/turn.jsonl"), "sessionId"))
	default:
		write(filepath.Join(s.Home, "sessions/2026/12/19/rollout-2026-12-19T12-00-00-"+thread+".jsonl"),
			`{"type":"session_meta","payload":{"id":"`+thread+`","cli_version":"0.178.0","cwd":"/workspace"}}`+"\n"+filler+
				`{"type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}`+"\n"+
				`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}`+"\n")
	}
	return s
}

// Every capture of a fenced visit, of its files alone too, refuses files that
// exceed the bound or that there is no room to copy: a repeat finds the same.
func TestFilesThatCannotBeSavedAreRefused(t *testing.T) {
	t.Parallel()
	for _, err := range []error{workspace.ErrByteLimit, workspace.ErrNoRoom} {
		if code := CaptureExitCode(refuseFiles(fmt.Errorf("capture: %w", err))); code != ExitStateRefused {
			t.Errorf("%v: code %d", err, code)
		}
	}
	if code := CaptureExitCode(refuseFiles(errors.New("input/output error"))); code != ExitCaptureFailed {
		t.Errorf("a failure: code %d", code)
	}
}
