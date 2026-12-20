package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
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
		person   = `"source":"cli","thread_source":"user",`
		subagent = `"source":{"subagent":{"thread_spawn":{"depth":1}}},"thread_source":"subagent",`
		review   = `"source":{"subagent":"review"},`
		exec     = `"source":"exec",`
		started  = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}` + "\n"
	)
	whole := journal("")
	first, _, _ := strings.Cut(whole, "\n")
	running := whole + started
	for name, tc := range map[string]struct {
		meta, rows string
		// want is empty for a stop that waits.
		want, waiting string
	}{
		"after /clear and a prompt":           {person, whole, laterThread, ""},
		"after /clear, its turn running":      {person, running, "", "the current Codex turn to complete"},
		"a fork with no prompt yet":           {person, first + "\n", selected, ""},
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
			r := stopAsked(s)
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
	if state, _, err := readCodexJournal(home, selected, 1<<20, launch{}); err != nil || state.ThreadID != selected {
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
			client := copilotClient(t, s)
			s.config.RolloutMaxBytes, s.launchID = 1<<20, fixtureSession
			write := func(id string, v session) {
				dir := filepath.Join(home, "session-state", id)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				for pid, open := range map[int]bool{client: v.open, client + 2: v.elsewhere} {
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
			if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != tc.want {
				t.Fatalf("stop: %+v, want %s", r, tc.want)
			}
		})
	}
}

// Copilot goes on with what runs in a session the person left with /new. A stop
// waits for it whichever session is kept, but not for work a fork only copied
// from the session it continues.
func TestCopilotStopWaitsForTheSessionLeftRunning(t *testing.T) {
	const first = "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a"
	data, err := os.ReadFile("../../internal/harness/testdata/copilot/turn.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	whole := string(data)
	row := func(kind, id, at string) string {
		return `{"type":"` + kind + `","data":{"toolCallId":"` + id + `"},"id":"` + id + `-` + kind +
			`","timestamp":"` + at + `"}` + "\n"
	}
	const during, later = "2026-10-24T09:00:00.000Z", "2026-10-24T10:00:00.000Z"
	tool, shell := row("tool.execution_start", "call", during), row("tool.user_requested", "call", during)
	done := row("tool.execution_complete", "call", later)
	// A fork starts after the rows it copied.
	start, rest, _ := strings.Cut(whole, "\n")
	at := strings.LastIndex(start, `"timestamp":"`) + len(`"timestamp":"`)
	forked := start[:at] + "2026-10-24T09:30:00.000Z" + start[at+len(during):] + "\n" + rest
	answered := strings.ReplaceAll(rest, "2026-10-24T08", "2026-10-24T11")
	const elsewhere = `the Copilot session left running to finish its turn or command: "Say hello"`
	const turnRuns = "the current Copilot turn to complete"
	for name, tc := range map[string]struct {
		// rows of the session left, which the process still has open if left,
		// and of the one opened later.
		rows    string
		open    bool
		opened  string
		waiting string
		// unused: the one opened later has no prompt of its own.
		unused bool
	}{
		"a tool":                             {whole + tool, true, whole, elsewhere, false},
		"a shell command":                    {whole + shell, true, whole, elsewhere, false},
		"a tool that ended":                  {whole + tool + done, true, whole, "", false},
		"a session let go":                   {whole + tool, false, whole, "", false},
		"a fork of a running tool":           {whole + tool, true, forked + tool, turnRuns, true},
		"a fork of a tool that ended":        {whole + tool + done, true, forked + tool, "", true},
		"a fork of a shell command, used on": {whole + shell + done, true, forked + shell + answered, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			bound := 10 * time.Second
			if tc.waiting != "" {
				bound = 300 * time.Millisecond
			}
			boundQuiesce(t, bound)
			_, _, home := recordedHomes(t)
			s := quitting(t, harness.NativeCopilot)
			client := copilotClient(t, s)
			s.config.RolloutMaxBytes, s.launchID = 1<<20, first
			write := func(id, rows string, open bool, ago time.Duration) {
				dir := filepath.Join(home, "session-state", id)
				events, at := filepath.Join(dir, "events.jsonl"), time.Now().Add(-ago)
				err := errors.Join(os.MkdirAll(dir, 0o700),
					os.WriteFile(events, []byte(strings.ReplaceAll(rows, first, id)), 0o600), os.Chtimes(events, at, at))
				if open && err == nil {
					err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("inuse.%d.lock", client)), nil, 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			write(first, tc.rows, tc.open, time.Minute)
			write(laterThread, tc.opened, true, 30*time.Second)
			want := laterThread
			if tc.unused {
				want = first
			}
			r := stopAsked(s)
			if tc.waiting != "" && (r.State != harness.NativeStopping || r.Waiting != tc.waiting) ||
				tc.waiting == "" && (r.State != harness.NativeStopped || r.ThreadID != want) {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// A "!" command that runs before any prompt leaves no conversation to keep, but
// it is still running.
func TestCopilotShellCommandBeforeAPromptIsNotTurnless(t *testing.T) {
	boundQuiesce(t, 300*time.Millisecond)
	data, err := os.ReadFile("../../internal/harness/testdata/copilot/turn.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	start, _, _ := strings.Cut(string(data), "\n")
	shell := `{"type":"tool.user_requested","data":{"toolCallId":"one"},"id":"one"}`
	s, _ := copilotVisit(t, start+"\n"+shell+"\n", time.Minute)
	s.gate()
	s.mu.Lock()
	s.life.gatedAt = time.Now().Add(-turnlessSettle)
	s.mu.Unlock()
	if r := s.quiesce(); r.State != harness.NativeStopping || r.Turnless {
		t.Fatalf("stop during a shell command: %+v", r)
	}
}

// Once a status reply named a conversation, the placement binds it, so a stop
// keeps it even when the turnless rule would discard it a moment later.
func TestStopKeepsTheConversationItNamed(t *testing.T) {
	boundQuiesce(t, time.Second)
	s, _ := copilotVisit(t, copilotEndedJournal(t, "interrupted-first-turn"), time.Minute)
	s.gate()
	named := s.status()
	s.mu.Lock()
	s.life.gatedAt = time.Now().Add(-turnlessSettle)
	s.mu.Unlock()
	if r := s.quiesce(); named.ThreadID == "" || r.State != harness.NativeStopped || r.Turnless ||
		r.ThreadID != named.ThreadID {
		t.Fatalf("named %+v, then stopped %+v", named, r)
	}
}

// A v0.3.2 executor checks that a gate and a quiesce of a resumed visit name the
// conversation it resumed, and asks for no status.
func TestStopRepliesSuitTheV032Executor(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	s, _ := codexVisit(t, journal(""), time.Minute)
	s.threadID, s.config.ThreadID = selected, selected
	for op, stop := range map[harness.NativeOp]struct {
		reply func() response
		state harness.NativeState
	}{harness.NativeGate: {s.gate, harness.NativeStopping}} {
		data, err := json.Marshal(stop.reply())
		if err == nil {
			_, err = harness.DecodeInitialNativeReply(data, op, stop.state, selected)
		}
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	data, err := json.Marshal(s.quiesce())
	if err == nil {
		_, err = harness.DecodeNativeReply(data, harness.NativeQuiesce, harness.NativeStopped, selected)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// That executor can't keep a conversation the person moved to, so its stop must
// not end the harness before finding that out.
func TestV032ExecutorDoesNotLoseAConversationMovedTo(t *testing.T) {
	boundQuiesce(t, 5*time.Second)
	home, _, _ := recordedHomes(t)
	writeThread(t, home, selected, "", journal(""), time.Minute)
	writeThread(t, home, laterThread, "", journal(""), 30*time.Second)
	s := quitting(t, harness.NativeCodex)
	s.threadID, s.config.ThreadID = selected, selected
	s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
	if r := s.gate(); r.ThreadID != selected {
		t.Fatalf("gate: %+v", r)
	}
	if r := s.quiesce(); r.State != harness.NativeStopping || r.Waiting == "" {
		t.Fatalf("stop: %+v", r)
	}
	if r := s.status(); r.ThreadID != laterThread {
		t.Fatalf("status: %+v", r)
	}
	if r := s.quiesce(); r.State != harness.NativeStopped || r.ThreadID != laterThread {
		t.Fatalf("stop once named: %+v", r)
	}
}

// A stop reads only the rollouts that bear on it. Older ones, which may be many,
// and files that are no rollout cost it nothing and can't hold it.
func TestCodexStopReadsOnlyTheRolloutsItNeeds(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	home, _, _ := recordedHomes(t)
	writeThread(t, home, selected, "", journal(""), time.Minute)
	writeThread(t, home, laterThread, "", "", time.Hour)
	old, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "*"+laterThread+".jsonl"))
	stray := filepath.Join(filepath.Dir(old[0]), "notes.jsonl")
	if err := errors.Join(os.Chmod(old[0], 0), os.WriteFile(stray, []byte("{}\n"), 0)); err != nil {
		t.Fatal(err)
	}
	s := quitting(t, harness.NativeCodex)
	s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
	s.launched.at = time.Now().Add(-10 * time.Minute)
	if r := s.quiesce(); r.State != harness.NativeStopped || r.ThreadID != selected {
		t.Fatalf("stop: %+v", r)
	}
}

// stopAsked stops as an executor does: it gates input and asks which
// conversation the stop keeps before it quiesces.
func stopAsked(s *server) response {
	s.gate()
	s.status()
	return s.quiesce()
}

// A home with more threads than a stop can check doesn't hold it forever: the
// stop keeps the conversation used last of those it read.
func TestCodexStopWhenThreadsCannotBeChecked(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	previous := codexMetaBudget
	codexMetaBudget = 100
	t.Cleanup(func() { codexMetaBudget = previous })
	home, _, _ := recordedHomes(t)
	writeThread(t, home, selected, "", journal(""), time.Minute)
	writeThread(t, home, laterThread, "", journal(""), 30*time.Second)
	s := quitting(t, harness.NativeCodex)
	s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
	if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != laterThread {
		t.Fatalf("stop: %+v", r)
	}
	// Once Codex ends by itself, its latest conversation is still saved.
	s.reports = nil
	out := captureStdout(t, func() { s.reportExit(s.native, harness.NativeExitSelf, 0) })
	if report, ok := harness.ParseNativeExitReport([]byte(out)); !ok || report.Thread != laterThread {
		t.Fatalf("exit: %+v", report)
	}
}

// A person can go back any number of times. A stop keeps the conversation.
func TestCodexStopAfterGoingBackManyTimes(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	home, _, _ := recordedHomes(t)
	writeBacks(t, home, 100)
	s := quitting(t, harness.NativeCodex)
	s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
	if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != selected || r.TurnID != "turn-100" {
		t.Fatalf("stop: %+v", r)
	}
}

// writeBacks writes a conversation in which the person went back n times.
func writeBacks(t *testing.T, home string, n int) {
	t.Helper()
	writeThread(t, home, selected, "", journal(""), time.Hour)
	before, end := selected, len(journal(""))
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
		rows := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cli_version":"0.178.0","cwd":"/workspace",`+
			`"source":"cli","history_base":{"thread_id":%q,"end_byte_offset":%d}}}`+"\n"+
			`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-%d"}}`+"\n"+
			`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-%d"}}`+"\n", selected, before, end, i, i)
		made := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second)
		name := filepath.Join(home, "sessions", "2026", "12", "19",
			"rollout-"+made.Format("2006-01-02T15-04-05")+"-"+selected+"_"+id+".jsonl")
		write(t, name, rows)
		written := time.Now().Add(-time.Hour + time.Duration(i)*time.Second)
		if err := os.Chtimes(name, written, written); err != nil {
			t.Fatal(err)
		}
		before, end = id, len(rows)
	}
}

// A conversation that can't be saved is named by a stop, and by the exit of a
// Codex that ended by itself, so the placement tries to save it and says that it
// is lost.
func TestCodexConversationThatCannotBeSaved(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	for name, tc := range map[string]struct {
		change func(home string) error
		max    int64
	}{
		"too large": {func(string) error { return nil }, 1000},
		"damaged": {func(home string) error {
			names, _ := filepath.Glob(filepath.Join(home, "sessions/2026/12/19/*"+selected+".jsonl"))
			return os.Remove(names[0])
		}, 1 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			home, _, _ := recordedHomes(t)
			writeBacks(t, home, 3)
			if err := tc.change(home); err != nil {
				t.Fatal(err)
			}
			s := quitting(t, harness.NativeCodex)
			s.threadID, s.config.InstructionDigest, s.config.RolloutMaxBytes = "", digest(), tc.max
			if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != selected {
				t.Fatalf("stop: %+v", r)
			}
			s.reports = nil
			out := captureStdout(t, func() { s.reportExit(s.native, harness.NativeExitSelf, 0) })
			if report, ok := harness.ParseNativeExitReport([]byte(out)); !ok || report.Thread != selected {
				t.Fatalf("exit: %+v", report)
			}
		})
	}
}

// copilotClient stands in for the processes of the installed Copilot: the
// supervisor starts a launcher, whose child is the client and marks the
// sessions it has open. A copilot the agent runs, client+2, is the child of the
// client's shell.
func copilotClient(t *testing.T, s *server) int {
	t.Helper()
	const client = 5000000
	previous := procDir
	t.Cleanup(func() { procDir = previous })
	procDir = testutil.PrivateDir(t)
	for pid, parent := range map[int]int{client: s.native.PID(), client + 1: client, client + 2: client + 1} {
		dir := filepath.Join(procDir, strconv.Itoa(pid))
		if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, "status"),
			fmt.Appendf(nil, "Name:\tcopilot\nPid:\t%d\nPPid:\t%d\n", pid, parent), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	return client
}

// copilotTurn is a prompt and its answer, or with failed its refusal, as Copilot
// records them at hour:00.
func copilotTurn(hour string, failed bool) string {
	end := `{"type":"assistant.turn_end","data":{},"id":"end-` + hour + `"}`
	if failed {
		end = `{"type":"assistant.turn_end","data":{},"id":"no-` + hour + `"}` + "\n" +
			`{"type":"session.error","data":{},"id":"error-` + hour + `"}`
	}
	answer := `{"type":"assistant.message","data":{"content":"DONE"},"id":"answer-` + hour + `"}` + "\n"
	if failed {
		answer = ""
	}
	return `{"type":"user.message","data":{"content":"GO"},"id":"prompt-` + hour +
		`","timestamp":"2026-10-24T` + hour + `:00:00.000Z"}` + "\n" +
		`{"type":"assistant.turn_start","data":{},"id":"start-` + hour + `"}` + "\n" + answer + end + "\n"
}

// Work started in one Copilot session can end after the person was answered in
// another, and an exit writes to all of them, so when a journal was written
// doesn't say where the person is. Their latest prompt does. In every case the
// first session is the one written last.
func TestCopilotStopKeepsTheSessionPromptedLast(t *testing.T) {
	const first = "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a"
	start := func(id, hour string) string {
		return `{"type":"session.start","data":{"sessionId":"` + id + `"},"id":"start-` + id +
			`","timestamp":"2026-10-24T` + hour + `:00:00.000Z"}` + "\n"
	}
	tool := `{"type":"tool.execution_start","data":{"toolCallId":"call"},"id":"tool"}` + "\n" +
		`{"type":"tool.execution_complete","data":{"toolCallId":"call"},"id":"tool-end"}` + "\n"
	// by is a turn whose prompt has these members besides.
	by := func(hour, members string) string {
		return strings.Replace(copilotTurn(hour, false), `"data":{`, `"data":{`+members+`,`, 1)
	}
	old := start(first, "08") + copilotTurn("09", false)
	answered := start(laterThread, "10") + copilotTurn("11", false)
	for name, tc := range map[string]struct {
		old, opened string
		want        string
	}{
		"a tool that outlived the next answer": {old + tool, answered, laterThread},
		"the same after a fork": {old + tool,
			start(laterThread, "10") + copilotTurn("09", false) + copilotTurn("11", false), laterThread},
		"a fork with no prompt":     {old + tool, start(laterThread, "10") + copilotTurn("09", false), first},
		"back in the first":         {old + copilotTurn("12", false), answered, first},
		"a command in the first":    {old + by("12", `"source":"command-7"`), answered, first},
		"an objective in the first": {old + by("12", `"source":"autopilot-objective"`), answered, first},
		"a queue in the first":      {old + by("12", `"source":"user","delivery":"queued"`), answered, first},
		"Autopilot in the first": {
			old + by("12", `"source":"autopilot","isAutopilotContinuation":true`), answered, laterThread},
		"a schedule in the first": {old + by("12", `"source":"schedule-1"`), answered, laterThread},
		"an agent's message in the first": {
			old + by("12", `"source":"agent-0a7c","agentAuthored":true`), answered, laterThread},
		"a source not known in the first": {old + by("12", `"source":"later"`), answered, laterThread},
		"Autopilot alone in a fork": {old + tool, start(laterThread, "10") + copilotTurn("09", false) +
			by("11", `"source":"autopilot","isAutopilotContinuation":true`), first},
		"a new one refused at once": {old + tool, start(laterThread, "10") + copilotTurn("11", true), first},
	} {
		for _, exited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, exited %v", name, exited), func(t *testing.T) {
				boundQuiesce(t, 10*time.Second)
				_, _, home := recordedHomes(t)
				s := quitting(t, harness.NativeCopilot)
				client := copilotClient(t, s)
				s.config.RolloutMaxBytes, s.launchID = 1<<20, first
				for id, rows := range map[string]string{first: tc.old, laterThread: tc.opened} {
					dir := filepath.Join(home, "session-state", id)
					events, at := filepath.Join(dir, "events.jsonl"), time.Now().Add(-time.Minute)
					if id == first {
						at = at.Add(10 * time.Second)
					}
					err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(events, []byte(rows), 0o600), os.Chtimes(events, at, at))
					if !exited && err == nil {
						err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("inuse.%d.lock", client)), nil, 0o600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if exited {
					_, _ = s.native.Stop(t.Context())
					if id, _, err := s.observeNativeTurn(); err != nil || id != tc.want {
						t.Fatalf("after the exit: %s, %v, want %s", id, err, tc.want)
					}
					return
				}
				if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != tc.want {
					t.Fatalf("stop: %+v, want %s", r, tc.want)
				}
			})
		}
	}
}

// Copilot records no end for a "!" command that died with its process. The
// process that opens the session next says so with session.resume, before the
// next prompt.
func TestCopilotCommandOfACrashedProcessHoldsNoStop(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	rows := copilotEndedJournal(t, "interrupted-then-completed") +
		`{"type":"tool.user_requested","data":{"toolCallId":"lost"},"id":"lost"}` + "\n" +
		`{"type":"assistant.turn_start","data":{},"id":"lost-turn"}` + "\n"
	resumed := `{"type":"session.resume","data":{},"id":"resumed"}` + "\n"
	for name, tc := range map[string]struct {
		rows string
		held bool
	}{
		"not reopened":          {rows, true},
		"reopened":              {rows + resumed, false},
		"reopened and prompted": {rows + resumed + copilotTurn("12", false), false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.held {
				boundQuiesce(t, 300*time.Millisecond)
			}
			s, _ := copilotVisit(t, tc.rows, time.Minute)
			if r := stopAsked(s); (r.State != harness.NativeStopped) != tc.held {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// The app server runs the conversations of several clients at once, so one can
// end its turn after another was answered. A stop keeps the one whose last turn
// began last, and waits for them all.
func TestCodexStopKeepsTheConversationPromptedLast(t *testing.T) {
	turn := func(id, hour, end string) string {
		return `{"timestamp":"2026-12-19T` + hour + `:00:00.000Z","type":"event_msg",` +
			`"payload":{"type":"task_started","turn_id":"` + id + `"}}` + "\n" + end
	}
	ended := func(id string) string {
		return `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"` + id + `"}}` + "\n"
	}
	first, _, _ := strings.Cut(journal(""), `{"type":"event_msg"`)
	for name, tc := range map[string]struct {
		old, want, waiting string
	}{
		"ended after the next answer": {first + turn("a", "09", ended("a")), laterThread, ""},
		"prompted again":              {first + turn("a", "09", ended("a")) + turn("c", "12", ended("c")), selected, ""},
		"still running": {first + turn("a", "09", ""), laterThread,
			"another Codex conversation to finish its turn"},
	} {
		t.Run(name, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			if tc.waiting != "" {
				boundQuiesce(t, 300*time.Millisecond)
			}
			home, _, _ := recordedHomes(t)
			writeThread(t, home, selected, `"source":"vscode",`, tc.old, 30*time.Second)
			writeThread(t, home, laterThread, `"source":"vscode",`, first+turn("b", "11", ended("b")), time.Minute)
			s := quitting(t, harness.NativeCodex)
			s.threadID, s.config.ThreadID = "", ""
			s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
			// The deadline waits for none of them and keeps the same one.
			if got, known := s.codexOpen(); !known || got != tc.want {
				t.Errorf("a deadline keeps %q, want %q", got, tc.want)
			}
			r := stopAsked(s)
			if tc.waiting != "" && (r.State != harness.NativeStopping || r.Waiting != tc.waiting) ||
				tc.waiting == "" && (r.State != harness.NativeStopped || r.ThreadID != tc.want) {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// After a person went back in a conversation, a stop keeps what it goes on
// with, also when the rollout it left shows no end of its last turn. They used
// it last when they prompted it last, whichever rollout that prompt is in.
func TestCodexStopKeepsTheConversationGoneBackIn(t *testing.T) {
	const back = "0badc0de-0000-4000-8000-00000000000a"
	whole := journal("")
	first, _, _ := strings.Cut(whole, "\n")
	based := strings.Replace(first, `"cwd":`, fmt.Sprintf(`"history_base":{"thread_id":%q,"end_byte_offset":%d},"cwd":`,
		selected, len(whole)), 1) + "\n"
	prompt := func(turn, at string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}`+"\n",
			at, turn)
	}
	const early, middle, late = "2026-12-19T12:00:01Z", "2026-12-19T12:00:02Z", "2026-12-19T12:00:03Z"
	ended := func(at string) string {
		return prompt("turn-new", at) + `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-new"}}` + "\n"
	}
	back1, back3 := prompt("turn-back", early), prompt("turn-back", late)
	for name, tc := range map[string]struct {
		// left are rows that the person took back, opened those of another
		// conversation's last turn, and on those after they went back.
		left, opened, on string
		thread, turn     string
	}{
		"and prompted":                     {back1, "", ended(middle), selected, "turn-new"},
		"and prompted nothing":             {back1, "", "", selected, "turn-one"},
		"after another conversation":       {back3, ended(middle), "", selected, "turn-one"},
		"before another was prompted":      {back1, ended(middle), "", laterThread, "turn-new"},
		"before another, and prompted now": {back1, ended(middle), ended(late), selected, "turn-new"},
	} {
		t.Run(name, func(t *testing.T) {
			home, _, _ := recordedHomes(t)
			writeThread(t, home, selected, "", whole+tc.left, time.Minute)
			if tc.opened != "" {
				writeThread(t, home, laterThread, "", whole+tc.opened, 30*time.Second)
			}
			path := filepath.Join(home, "sessions", "2026", "12", "19",
				"rollout-2026-12-19T12-00-01-"+selected+"_"+back+".jsonl")
			if err := os.WriteFile(path, []byte(based+tc.on), 0o600); err != nil {
				t.Fatal(err)
			}
			s := &server{threadID: selected, config: config{RolloutMaxBytes: 1 << 20}}
			if got, known := s.codexOpen(); !known || got != tc.thread {
				t.Errorf("a deadline keeps %s, want %s", got, tc.thread)
			}
			state, _, err := readCodexJournal(home, selected, 1<<20, launch{})
			if err != nil || state.ThreadID != tc.thread {
				t.Fatalf("keeps %s, %v", state.ThreadID, err)
			}
			if turn, _, err := harness.EndedCodexTurn(state, 1<<20); err != nil || turn != tc.turn {
				t.Fatalf("ends with %s, %v", turn, err)
			}
		})
	}
}

// No wait repairs a conversation that is damaged or larger than any checkpoint.
// Once its turn ended the stop ends the agent and names the conversation, whose
// capture then says that it is lost. While a turn runs, the stop waits for it.
func TestStopEndsWhenNothingCanSaveTheConversation(t *testing.T) {
	copilot, err := os.ReadFile("../../internal/harness/testdata/copilot/turn.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(copilot), `"sessionId":"`)
	recorded, _, _ := strings.Cut(rest, `"`)
	const junk = "{not a row}\n"
	claudeRows, err := os.ReadFile(claudeEndedFixtures + "interrupted-reply.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ = strings.Cut(string(claudeRows), `"sessionId":"`)
	before, _, _ := strings.Cut(rest, `"`)
	claude := strings.ReplaceAll(string(claudeRows), before, selected)
	const copilotTool = `{"type":"tool.execution_start","data":{"toolCallId":"one"},"id":"one"}` + "\n"
	const codexStarted = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}` + "\n"
	big := func(rows, filler string) string {
		first, rest, _ := strings.Cut(rows, "\n")
		return first + "\n" + strings.Repeat(filler+"\n", 20<<10/len(filler)) + rest
	}
	const filler = `{"type":"filler","payload":{},"data":{}}`
	small, copilotLarge := int64(len(copilot)), big(string(copilot), filler)
	for name, tc := range map[string]struct {
		kind harness.NativeKind
		rows string
		max  int64
		ends bool
	}{
		"codex, too large":                   {harness.NativeCodex, big(journal(""), filler), 8 << 10, true},
		"codex, damaged":                     {harness.NativeCodex, journal("") + junk, 1 << 20, true},
		"codex, too large with a turn":       {harness.NativeCodex, big(journal(""), filler) + codexStarted, 8 << 10, false},
		"codex, damaged with a turn":         {harness.NativeCodex, journal("") + junk + codexStarted, 1 << 20, false},
		"claude, too large":                  {harness.NativeClaude, big(claude, filler), 8 << 10, true},
		"claude, damaged":                    {harness.NativeClaude, claude + junk, 1 << 20, true},
		"copilot, too large":                 {harness.NativeCopilot, copilotLarge, small, true},
		"copilot, damaged":                   {harness.NativeCopilot, string(copilot) + junk, 1 << 20, true},
		"copilot, too large, a tool running": {harness.NativeCopilot, copilotLarge + copilotTool, small, false},
	} {
		t.Run(name, func(t *testing.T) {
			bound := 10 * time.Second
			if !tc.ends {
				bound = 300 * time.Millisecond
			}
			boundQuiesce(t, bound)
			s := quitting(t, tc.kind)
			s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), tc.max
			recordedHomes(t)
			writeChat(t, s, selected, strings.ReplaceAll(tc.rows, recorded, selected), time.Minute)
			s.launchID = selected
			s.claudeIs(t, selected)
			r := stopAsked(s)
			if tc.ends && (r.State != harness.NativeStopped || r.ThreadID != selected || r.Error != "") ||
				!tc.ends && (r.State != harness.NativeStopping || !strings.Contains(r.Waiting, "current")) {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}

// A rollout that the conversation continues, cut short, is damage too, and no
// running turn.
func TestCodexStopEndsWhenWhatItContinuesWasCutShort(t *testing.T) {
	boundQuiesce(t, 10*time.Second)
	home, _, _ := recordedHomes(t)
	writeBacks(t, home, 2)
	base, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "*"+selected+".jsonl"))
	// Cutting it makes it the rollout written last.
	at := time.Now().Add(-time.Minute)
	if err := errors.Join(os.Truncate(base[0], 40), os.Chtimes(base[0], at, at)); err != nil {
		t.Fatal(err)
	}
	s := quitting(t, harness.NativeCodex)
	s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
	if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != selected {
		t.Fatalf("stop: %+v", r)
	}
}

// Rollouts whose end shows no start of a turn are read back only so far in all.
func TestCodexStopReadsRolloutsWithoutATurnWithinABudget(t *testing.T) {
	home, _, _ := recordedHomes(t)
	first, _, _ := strings.Cut(journal(""), "\n")
	for i := range 2*codexTurnReads + 2 {
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
		writeThread(t, home, id, "", first+"\n"+strings.Repeat("{}\n", 100<<10), time.Minute)
	}
	if _, _, err := readCodexJournal(home, "", 256<<10, launch{}); !errors.Is(err, harness.ErrCodexThreads) {
		t.Fatalf("read every rollout: %v", err)
	}
}

// writeChat writes the conversation chat of s's harness, last written ago before
// now, and marks it open where the client marks those.
func writeChat(t *testing.T, s *server, chat, rows string, ago time.Duration) (path string) {
	t.Helper()
	switch s.config.Harness {
	case harness.NativeCodex:
		writeThread(t, codexHome, chat, "", rows, ago)
		found, _ := filepath.Glob(filepath.Join(codexHome, "sessions", "*", "*", "*", "*"+chat+".jsonl"))
		return found[0]
	case harness.NativeClaude:
		relative, err := harness.ClaudeProjectPath(workspace, chat)
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(claudeHome, filepath.FromSlash(relative))
	case harness.NativeCopilot:
		path = filepath.Join(copilotHome, "session-state", chat, "events.jsonl")
	}
	at := time.Now().Add(-ago)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(rows), 0o600),
		os.Chtimes(path, at, at)); err != nil {
		t.Fatal(err)
	}
	if s.config.Harness == harness.NativeCopilot {
		lock := filepath.Join(filepath.Dir(path), fmt.Sprintf("inuse.%d.lock", s.native.PID()))
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// claudeIs has Claude Code's status record say that it is idle in chat.
func (s *server) claudeIs(t *testing.T, chat string) {
	t.Helper()
	if s.config.Harness != harness.NativeClaude {
		return
	}
	if err := os.MkdirAll(filepath.Join(claudeHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeClaudeStatus(t, s.native.PID(), chat, "idle", time.Minute)
}

// Two things in a conversation's file look like work and never change again: a last
// row that a failed write cut short, though the client stays open, and a turn that
// an earlier visit left without its end. Neither holds a stop, in the open
// conversation or another one. A row still being written does, until it is whole or
// the file is still.
func TestNothingThatCannotChangeHoldsAStop(t *testing.T) {
	const before, half = 10 * time.Minute, `{"type":"event_msg","payl`
	for _, kind := range harness.ManagedKinds() {
		sandbox := interrupted.New(t, kind)
		data, err := os.ReadFile(sandbox.Journal)
		if err != nil {
			t.Fatal(err)
		}
		unended := strings.ReplaceAll(string(data), interrupted.Thread, selected)
		whole := endedChat(t, kind)
		for name, tc := range map[string]struct {
			rows, other string
			// launched: the files were there when the client started.
			launched bool
			// writing: the last write is under way.
			writing, waits bool
		}{
			"a last row cut short":                        {rows: whole + half},
			"a last row without its newline":              {rows: strings.TrimSuffix(whole, "\n")},
			"a last row being written":                    {rows: whole + half, writing: true, waits: true},
			"a turn cut by an earlier visit":              {rows: unended, launched: true},
			"a turn of this visit":                        {rows: unended, waits: true},
			"another chat's last row cut short":           {rows: whole, other: whole + half},
			"another chat's only row cut short":           {rows: whole, other: half},
			"another chat's row being written":            {rows: whole, other: half, writing: true, waits: true},
			"another chat's turn cut by an earlier visit": {rows: whole, other: unended, launched: true},
		} {
			if kind == harness.NativeClaude && (name == "a turn of this visit" || tc.other != "" && tc.waits) {
				// Its status record says when a turn runs, and it has one conversation open.
				continue
			}
			t.Run(string(kind)+", "+name, func(t *testing.T) {
				if tc.waits {
					boundQuiesce(t, 300*time.Millisecond)
				} else {
					boundQuiesce(t, 20*time.Second)
					previous, previousTurnless := inputSettle, turnlessSettle
					inputSettle, turnlessSettle = 50*time.Millisecond, 50*time.Millisecond
					t.Cleanup(func() { inputSettle, turnlessSettle = previous, previousTurnless })
				}
				recordedHomes(t)
				s := quitting(t, kind)
				s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 8<<20
				s.threadID, s.config.ThreadID = selected, selected
				ago, otherAgo := time.Minute, 2*time.Minute
				if tc.writing {
					ago, otherAgo = 0, 0
				}
				if tc.other != "" {
					writeChat(t, s, laterThread, strings.ReplaceAll(tc.other, selected, laterThread), otherAgo)
				}
				writeChat(t, s, selected, tc.rows, ago)
				s.claudeIs(t, selected)
				if tc.launched {
					s.launched = newLaunch(*nativeAdapters[kind].home, kind)
				}
				s.launched.at = time.Now().Add(-before)
				r := stopAsked(s)
				if tc.waits && r.State != harness.NativeStopping ||
					!tc.waits && (r.State != harness.NativeStopped || r.ThreadID != selected || r.Error != "") {
					t.Fatalf("stop: %+v", r)
				}
			})
		}
	}
}

// endedChat is a recorded conversation of kind, as selected, whose turn ended.
func endedChat(t *testing.T, kind harness.NativeKind) string {
	t.Helper()
	name := map[harness.NativeKind]string{harness.NativeClaude: claudeEndedFixtures + "interrupted-reply.jsonl",
		harness.NativeCopilot: "../../internal/harness/testdata/copilot/turn.jsonl"}[kind]
	if name == "" {
		return journal("")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(data), `"sessionId":"`)
	recorded, _, _ := strings.Cut(rest, `"`)
	return strings.ReplaceAll(string(data), recorded, selected)
}
