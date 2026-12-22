package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// A chat file that the agent closed to its own user never holds a stop: the
// supervisor reads it, and gives its mode back.
func TestAClosedChatFileHoldsNoStop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	home, _, _ := recordedHomes(t)
	writeThread(t, home, selected, "", journal(""), 2*time.Hour)
	path := filepath.Join(home, "sessions", "2026", "12", "19", "rollout-2026-12-19T12-00-00-"+selected+".jsonl")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	s := newServer(config{Harness: harness.NativeCodex, RolloutMaxBytes: 1 << 20}, false)
	if got := s.waitingFor(); got == "Codex, whose conversation files are damaged" {
		t.Errorf("waits for %q", got)
	}
	if thread, _, err := s.observeCodexTurn(); err != nil || thread != selected {
		t.Errorf("the stop would wait: %q, %v", thread, err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("the chat file was left as %v: %v", info.Mode(), err)
	}
}

// One that can't be read at all, as its owner can't change its mode, is named by the
// stop, which goes on once it is still.
func TestAnUnreadableChatFileHoldsNoStop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	home, _, _ := recordedHomes(t)
	writeThread(t, home, selected, "", journal(""), 2*time.Hour)
	path := filepath.Join(home, "sessions", "2026", "12", "19", "rollout-2026-12-19T12-00-00-"+selected+".jsonl")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	// An immutable file keeps its mode: only macOS lets its owner make one.
	if err := exec.Command("chflags", "uchg", path).Run(); err != nil {
		t.Skip("no immutable files here:", err)
	}
	t.Cleanup(func() {
		_ = exec.Command("chflags", "nouchg", path).Run()
		_ = os.Chmod(path, 0o600)
	})
	s := newServer(config{Harness: harness.NativeCodex, RolloutMaxBytes: 1 << 20}, false)
	s.life.phase = phaseGated
	if thread, _, err := s.observeCodexTurn(); err != nil || thread != selected {
		t.Errorf("the stop would wait: %q, %v", thread, err)
	}
}

// The same holds for every agent: the open chat that even its owner can't read is
// named by the stop, which ends once the chat is still.
func TestAnUnreadableOpenChatIsNamedByEveryStop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	copilot, err := os.ReadFile("../../internal/harness/testdata/copilot/turn.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(copilot), `"sessionId":"`)
	recorded, _, _ := strings.Cut(rest, `"`)
	claudeRows, err := os.ReadFile(claudeEndedFixtures + "interrupted-reply.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ = strings.Cut(string(claudeRows), `"sessionId":"`)
	before, _, _ := strings.Cut(rest, `"`)
	for kind, rows := range map[harness.NativeKind]string{
		harness.NativeCodex:   journal(""),
		harness.NativeClaude:  strings.ReplaceAll(string(claudeRows), before, selected),
		harness.NativeCopilot: strings.ReplaceAll(string(copilot), recorded, selected),
	} {
		t.Run(string(kind), func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			s := quitting(t, kind)
			s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
			recordedHomes(t)
			writeChat(t, s, selected, rows, time.Minute)
			s.launchID = selected
			s.claudeIs(t, selected)
			lockChats(t)
			if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != selected || r.Error != "" {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// lockChats makes every chat file of the agents' homes unreadable, even to its
// owner, who can't change an immutable file's mode.
func lockChats(t *testing.T) {
	t.Helper()
	for _, home := range []string{codexHome, claudeHome, copilotHome} {
		_ = filepath.WalkDir(home, func(name string, entry os.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(name, ".jsonl") {
				return nil
			}
			if err := os.Chmod(name, 0); err != nil {
				t.Fatal(err)
			}
			if err := exec.Command("chflags", "uchg", name).Run(); err != nil {
				_ = os.Chmod(name, 0o600)
				t.Skip("no immutable files here:", err)
			}
			t.Cleanup(func() {
				_ = exec.Command("chflags", "nouchg", name).Run()
				_ = os.Chmod(name, 0o600)
			})
			return nil
		})
	}
}
