package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

// What only a running harness shows is noted before the kill, and the journals,
// which the agent writes, are read after it: at the deadline and at a signal.
func TestJournalsAreReadAfterTheKill(t *testing.T) {
	for name, end := range map[string]func(*server){
		"deadline": func(s *server) { s.expire() }, "signal": (*server).terminate} {
		t.Run(name, func(t *testing.T) {
			native := startIdleNative(t)
			runs := func() string {
				select {
				case <-native.Done():
					return "killed"
				default:
					return "running"
				}
			}
			var seen []string
			withAdapter(t, harness.NativeCopilot, func(a *nativeAdapter) {
				a.note = func(int) map[string]bool { seen = append(seen, "note "+runs()); return map[string]bool{"mine": true} }
				a.open = func(s *server) string {
					seen = append(seen, "open "+runs())
					if !s.copilotOpen["mine"] {
						t.Error("the note is not there for the lookup")
					}
					return interrupted.Thread
				}
			})
			s := watched(t, native)
			s.config, s.threadID = config{Harness: harness.NativeCopilot}, ""
			s.deadline = time.Now().Add(time.Hour)
			reports := ended(t, s, func() { end(s) })
			if !slices.Equal(seen, []string{"note running", "open killed"}) {
				t.Errorf("read %q", seen)
			}
			if len(reports) != 1 || reports[0].Thread != interrupted.Thread {
				t.Errorf("reports %+v", reports)
			}
		})
	}
}

// Whatever the agent leaves in its home, it is killed at once at its deadline,
// and the supervisor, which ends what the kill did not reach, soon after. A
// lookup that takes too long is never reported as no conversation.
func TestTheAgentCannotPutOffItsDeadline(t *testing.T) {
	const bound = time.Second
	for _, kind := range harness.ManagedKinds() {
		t.Run(string(kind), func(t *testing.T) {
			adapter := nativeAdapters[kind]
			home := *adapter.home
			t.Cleanup(func() { *adapter.home = home })
			*adapter.home = testutil.PrivateDir(t)
			hostileHome(t, kind, *adapter.home)
			s := watched(t, startIdleNative(t))
			s.config = config{Harness: kind, RolloutMaxBytes: harness.NativeRolloutMaxBytes}
			s.deadline = time.Now().Add(-time.Millisecond)
			start := time.Now()
			go s.expire()
			<-s.native.Done()
			if ran := time.Since(start); ran > bound {
				t.Errorf("ran %s past its deadline", ran)
			}
			select {
			case <-s.done:
			case <-time.After(openWait + 5*time.Second):
				t.Error("the supervisor did not finish")
			}
		})
	}
	t.Run("endless", func(t *testing.T) {
		previous := openWait
		openWait = 100 * time.Millisecond
		t.Cleanup(func() { openWait = previous })
		endless := make(chan struct{})
		t.Cleanup(func() { close(endless) })
		withAdapter(t, harness.NativeCopilot, func(a *nativeAdapter) {
			a.note = func(int) map[string]bool { <-endless; return nil }
			a.open = func(*server) string { <-endless; return "" }
		})
		s := watched(t, startIdleNative(t))
		s.config, s.threadID = config{Harness: harness.NativeCopilot}, ""
		s.deadline = time.Now().Add(-time.Millisecond)
		start := time.Now()
		reports := ended(t, s, func() { s.expire() })
		if ran := time.Since(start); ran > noteWait+bound {
			t.Errorf("took %s", ran)
		}
		if len(reports) != 1 || reports[0].Cause != harness.NativeExitTerminated || reports[0].Thread != "" {
			t.Errorf("reports %+v", reports)
		}
	})
}

// hostileHome fills a home with the largest journals the supervisor reads.
func hostileHome(t *testing.T, kind harness.NativeKind, home string) {
	t.Helper()
	for i := range 400 {
		id := fmt.Sprintf("01a126e8-288d-7350-9b52-%012d", i)
		path := map[harness.NativeKind]string{
			harness.NativeCopilot: filepath.Join("session-state", id, "events.jsonl"),
			harness.NativeCodex:   filepath.Join("sessions", "2026", "12", "19", "rollout-2026-12-19T12-00-00-"+id+".jsonl"),
			harness.NativeClaude:  filepath.Join("projects", "-workspace-session-workspace", id+".jsonl"),
		}[kind]
		path = filepath.Join(home, path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600),
			os.Truncate(path, harness.NativeRolloutMaxBytes)); err != nil {
			t.Fatal(err)
		}
	}
}
