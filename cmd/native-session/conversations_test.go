package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	laterThread  = "0badc0de-0000-4000-8000-000000000001"
	latestThread = "0badc0de-0000-4000-8000-000000000002"
)

// quitting is a running stand-in harness that quits when asked to.
func quitting(t *testing.T, kind harness.NativeKind) *server {
	t.Helper()
	s, _ := stopping(t, kind, quittingHarness, time.Time{})
	if !testutil.Eventually(30*time.Second, func() bool { return strings.Contains(string(s.native.Tail(64)), "ready") }) {
		t.Fatal("the stand-in harness did not start")
	}
	return s
}

// writeThread writes a Codex rollout of thread, last written ago before now.
// meta adds fields to its first row.
func writeThread(t *testing.T, home, thread, meta, rows string, ago time.Duration) {
	t.Helper()
	rows = strings.ReplaceAll(strings.Replace(rows, `"cwd":`, meta+`"cwd":`, 1), selected, thread)
	path := filepath.Join(home, "sessions", "2026", "12", "19", "rollout-2026-12-19T12-00-00-"+thread+".jsonl")
	written := time.Now().Add(-ago)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(rows), 0o600),
		os.Chtimes(path, written, written)); err != nil {
		t.Fatal(err)
	}
}

// Codex starts a rollout for each conversation, and for threads of its own. A
// stop keeps the one the person used last, and waits while any of them works.
func TestCodexStopKeepsTheConversationUsedLast(t *testing.T) {
	const (
		person    = `"source":"cli","thread_source":"user",`
		subagent  = `"source":{"subagent":{"thread_spawn":{"depth":1}}},"thread_source":"subagent",`
		review    = `"source":{"subagent":"review"},`
		exec      = `"source":"exec",`
		started   = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}` + "\n"
		withoutID = `{"type":"session_meta"`
	)
	whole := journal("")
	first, _, _ := strings.Cut(whole, "\n")
	halfRow := strings.TrimSuffix(whole, "\n")
	running := whole + started
	for name, tc := range map[string]struct {
		meta, rows string
		// want is empty for a stop that waits.
		want, waiting string
	}{
		"after /clear and a prompt":           {person, whole, laterThread, ""},
		"after /clear, its turn running":      {person, running, "", "the current Codex turn to complete"},
		"a fork with no prompt yet":           {person, first + "\n", selected, ""},
		"its first row half written":          {person, withoutID, "", "the current Codex turn to complete"},
		"its last row half written":           {person, halfRow, "", "the current Codex turn to complete"},
		"a subagent that ended":               {subagent, whole, selected, ""},
		"a subagent still running":            {subagent, running, "", "a Codex subagent to finish its turn"},
		"a review that ended":                 {review, whole, selected, ""},
		"a codex exec the agent ran":          {exec, whole, selected, ""},
		"a codex exec killed during its turn": {exec, running, selected, ""},
	} {
		t.Run(name, func(t *testing.T) {
			bound := 300 * time.Millisecond
			if tc.want != "" {
				bound = 10 * time.Second
			}
			boundQuiesce(t, bound)
			home, _, _ := recordedHomes(t)
			writeThread(t, home, selected, person, whole, time.Minute)
			writeThread(t, home, laterThread, tc.meta, tc.rows, 30*time.Second)
			s := quitting(t, harness.NativeCodex)
			s.threadID, s.config.ThreadID = selected, selected
			s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
			r := s.quiesce()
			if tc.want == "" && (r.State != harness.NativeStopping || r.Waiting != tc.waiting) ||
				tc.want != "" && (r.State != harness.NativeStopped || r.ThreadID != tc.want) {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// Two rollouts written at the same moment, as a restore can leave them, are
// told apart by the conversation the visit resumed.
func TestCodexResumedConversationWinsATie(t *testing.T) {
	home, _, _ := recordedHomes(t)
	at := time.Now().Add(-time.Minute)
	for _, thread := range []string{latestThread, selected, laterThread} {
		writeThread(t, home, thread, "", journal(""), time.Minute)
		path, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "*"+thread+".jsonl"))
		if err := os.Chtimes(path[0], at, at); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, err := readCodexJournal(home, selected, 1<<20); err != nil || state.ThreadID != selected {
		t.Fatalf("%s, %v", state.ThreadID, err)
	}
}

// Copilot marks the sessions it has open by its process. A stop keeps the one
// of the supervised process written last, or before that one has a prompt, the
// one used before it.
func TestCopilotStopKeepsTheOpenSession(t *testing.T) {
	const fixtureSession = "b0f6a3de-6b8f-4d0e-9c2b-6f6b8f0e7a11"
	data, err := os.ReadFile("../../internal/harness/testdata/copilot/turn.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(data), `"sessionId":"`)
	recorded, _, _ := strings.Cut(rest, `"`)
	type session struct {
		// rows is empty for a session with no prompt yet.
		rows string
		// open by the supervised process, or by another one.
		open, elsewhere bool
		ago             time.Duration
	}
	whole := string(data)
	for name, tc := range map[string]struct {
		later session
		// left: the client let go of the first session.
		left bool
		want string
	}{
		"after /clear and a prompt":    {session{whole, true, false, 30 * time.Second}, true, laterThread},
		"after /clear with no prompt":  {session{"", true, false, 0}, true, fixtureSession},
		"a fork that was used":         {session{whole, true, false, 30 * time.Second}, false, laterThread},
		"a fork, then back to the old": {session{whole, true, false, 2 * time.Minute}, false, fixtureSession},
		"a copilot the agent ran":      {session{whole, false, true, 30 * time.Second}, false, fixtureSession},
		"one nobody has open":          {session{whole, false, false, 30 * time.Second}, false, fixtureSession},
	} {
		t.Run(name, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			_, _, home := recordedHomes(t)
			s := quitting(t, harness.NativeCopilot)
			s.config.RolloutMaxBytes, s.launchID = 1<<20, fixtureSession
			write := func(id string, v session) {
				dir := filepath.Join(home, "session-state", id)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				for pid, open := range map[int]bool{s.native.PID(): v.open, 7: v.elsewhere} {
					if open {
						if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("inuse.%d.lock", pid)), nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				if v.rows == "" {
					return
				}
				events, at := filepath.Join(dir, "events.jsonl"), time.Now().Add(-v.ago)
				if err := errors.Join(os.WriteFile(events, []byte(strings.ReplaceAll(v.rows, recorded, id)), 0o600),
					os.Chtimes(events, at, at)); err != nil {
					t.Fatal(err)
				}
			}
			write(fixtureSession, session{whole, !tc.left, false, time.Minute})
			write(laterThread, tc.later)
			if r := s.quiesce(); r.State != harness.NativeStopped || r.ThreadID != tc.want {
				t.Fatalf("stop: %+v, want %s", r, tc.want)
			}
		})
	}
}
