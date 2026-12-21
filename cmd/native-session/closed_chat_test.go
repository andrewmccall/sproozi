package main

import (
	"os"
	"os/exec"
	"path/filepath"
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
