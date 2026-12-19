package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// At its deadline every managed harness's supervisor names the open
// conversation, though its last turn has no end, and names none when nothing
// was written. A visit that resumes such a conversation knows its cut turn.
func TestEveryAdapterNamesTheOpenConversationAtADeadline(t *testing.T) {
	for _, kind := range harness.ManagedKinds() {
		t.Run(string(kind), func(t *testing.T) {
			adapter := nativeAdapters[kind]
			previous := *adapter.home
			t.Cleanup(func() { *adapter.home = previous })
			*adapter.home = testutil.PrivateDir(t)
			c := config{Harness: kind, RolloutMaxBytes: 8 << 20}
			s := &server{config: c, launchID: interrupted.Thread}
			if got := adapter.open(s); got != "" {
				t.Errorf("a visit with no turn names %q", got)
			}
			if turn := interruptedTurn(adapter, c, interrupted.Thread); turn != "" {
				t.Errorf("an empty home has interrupted turn %q", turn)
			}

			sandbox := interrupted.New(t, kind, "Approved")
			path, err := filepath.Rel(sandbox.Home, sandbox.Journal)
			if err != nil {
				t.Fatal(err)
			}
			if kind == harness.NativeClaude {
				// Its transcript's path names the workspace.
				if path, err = harness.ClaudeProjectPath(workspace, interrupted.Thread); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := os.ReadFile(sandbox.Journal)
			if err != nil {
				t.Fatal(err)
			}
			path = filepath.Join(*adapter.home, path)
			if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, rows, 0o600); err != nil {
				t.Fatal(err)
			}
			s.config.ThreadID, s.threadID = interrupted.Thread, interrupted.Thread
			if got := adapter.open(s); got != interrupted.Thread {
				t.Errorf("names %q", got)
			}
			if interruptedTurn(adapter, c, interrupted.Thread) == "" {
				t.Error("the resumed visit does not know its interrupted turn")
			}
		})
	}
}

// The open conversation is looked up while the harness runs, before the
// deadline kills it: Copilot's sessions name the client's process, which can't
// be matched to the supervised one once it is gone.
func TestTheDeadlineLooksUpTheOpenConversationBeforeItKills(t *testing.T) {
	native := startIdleNative(t)
	var running []bool
	withAdapter(t, harness.NativeCopilot, func(a *nativeAdapter) {
		a.open = func(*server) string {
			select {
			case <-native.Done():
				running = append(running, false)
			default:
				running = append(running, true)
			}
			return ""
		}
	})
	s := &server{native: native, life: lifecycle{phase: phaseActive}, done: make(chan struct{}),
		config: config{Harness: harness.NativeCopilot}}
	if !s.expire() || len(running) == 0 || !running[0] {
		t.Fatalf("looked up while running: %v", running)
	}
}
