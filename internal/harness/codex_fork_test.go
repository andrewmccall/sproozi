package harness

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	codexForkThread  = "0badc0de-0000-4000-8000-000000000001"
	codexForkTwice   = "0badc0de-0000-4000-8000-000000000002"
	codexForkedTurn  = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-fork"}}` + "\n"
	codexForkedReply = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-fork","last_agent_message":"FORK_ANSWER"}}` + "\n"
)

func codexForkPath(thread string) string {
	return "sessions/2026/12/19/rollout-2026-12-19T12-00-00-" + thread + ".jsonl"
}

// codexForkOf is the rollout Codex 0.178.0 writes for a fork: its own rows
// only, with where it left the thread it continues.
func codexForkOf(thread, base string, end int, rows ...string) []byte {
	return fmt.Appendf(nil, `{"type":"session_meta","payload":{"id":%q,"cli_version":"0.178.0","cwd":"/workspace","source":"cli",`+
		`"thread_source":"user","forked_from_id":%q,"history_base":{"thread_id":%q,"end_byte_offset":%d}}}`+"\n%s",
		thread, base, base, end, strings.Join(rows, ""))
}

func writeRollout(t *testing.T, home, path string, data []byte) {
	t.Helper()
	path = filepath.Join(home, filepath.FromSlash(path))
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, data, 0o600)); err != nil {
		t.Fatal(err)
	}
}

// codexForkedHome holds a conversation, its fork, and a fork of that fork. The
// first went on after it was forked.
func codexForkedHome(t *testing.T) string {
	t.Helper()
	home := testutil.PrivateDir(t)
	base := codexJournal(codexCompleted)
	writeRollout(t, home, base.Path, append(bytes.Clone(base.Rollout), codexSecondStarted...))
	first := codexForkOf(codexForkThread, nativeThread, len(base.Rollout), codexForkedTurn, codexForkedReply)
	writeRollout(t, home, codexForkPath(codexForkThread), first)
	writeRollout(t, home, codexForkPath(codexForkTwice), codexForkOf(codexForkTwice, codexForkThread, len(first)))
	return home
}

// A fork's rollout holds only what came after it, so a stop keeps the rollouts
// it continues with it, and a resume restores them all. What its base did
// after the fork is no part of it.
func TestCodexForkIsKeptWithWhatItContinues(t *testing.T) {
	home := codexForkedHome(t)
	for thread, bases := range map[string][]string{codexForkThread: {nativeThread}, codexForkTwice: {codexForkThread, nativeThread}} {
		state, err := CaptureCodexState(home, thread, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, base := range state.Bases {
			got = append(got, base.ThreadID)
		}
		if !slices.Equal(got, bases) {
			t.Fatalf("%s continues %v, want %v", thread, got, bases)
		}
		if err = ValidateCodexContinuity(state, fmt.Sprintf("%x", sha256.Sum256([]byte(codexApproved))), 1<<20); err != nil {
			t.Fatalf("%s: %v", thread, err)
		}
		if turn, completed, err := EndedCodexTurn(state, 1<<20); err != nil || !completed || turn != "turn-fork" {
			t.Fatalf("%s ended %q, %v, %v", thread, turn, completed, err)
		}
		if text, err := state.FinalText(1 << 20); err != nil || text != "FORK_ANSWER" {
			t.Fatalf("%s answered %q, %v", thread, text, err)
		}
		next := testutil.PrivateDir(t)
		if err = RestoreCodexState(next, state, 1<<20); err != nil {
			t.Fatal(err)
		}
		again, err := CaptureCodexState(next, thread, 1<<20)
		if err != nil || !bytes.Equal(again.Rollout, state.Rollout) || len(again.Bases) != len(state.Bases) {
			t.Fatalf("restored %s: %+v, %v", thread, again, err)
		}
		if _, err = CaptureCodexState(home, thread, int64(state.Size())-1); err == nil {
			t.Fatalf("%s exceeds the limit with its bases", thread)
		}
	}
}

// Restoring a fork installs each base under the same rules as the conversation
// itself, and only a base its rollout continues.
func TestCodexForkRefusesAnotherBase(t *testing.T) {
	good, err := CaptureCodexState(codexForkedHome(t), codexForkTwice, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(s *CodexState){
		"no base":          func(s *CodexState) { s.Bases = nil },
		"one base missing": func(s *CodexState) { s.Bases = s.Bases[:1] },
		"bases swapped":    func(s *CodexState) { slices.Reverse(s.Bases) },
		"base too many": func(s *CodexState) {
			s.Bases = append(s.Bases, CodexBase{ThreadID: "0badc0de-0000-4000-8000-000000000003"})
		},
		"base twice":           func(s *CodexState) { s.Bases = append(s.Bases, s.Bases[0]) },
		"base outside":         func(s *CodexState) { s.Bases[1].Path = "../" + s.Bases[1].Path },
		"base of another name": func(s *CodexState) { s.Bases[1].Path = codexForkPath(codexForkTwice) },
		"base cut short":       func(s *CodexState) { s.Bases[1].Rollout = s.Bases[1].Rollout[:100] },
		"offset inside a row": func(s *CodexState) {
			s.Bases[1].Rollout = append([]byte("{}"), s.Bases[1].Rollout...)
		},
		"a base of no fork": func(s *CodexState) {
			s.ThreadID, s.Path, s.Rollout, s.Bases = nativeThread, s.Bases[1].Path, codexJournal(codexCompleted).Rollout, s.Bases[:1]
		},
	} {
		t.Run(name, func(t *testing.T) {
			state, home := good, testutil.PrivateDir(t)
			state.Bases = slices.Clone(good.Bases)
			change(&state)
			if err := RestoreCodexState(home, state, 1<<20); err == nil {
				t.Fatal("restored")
			}
			if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
				t.Fatalf("a refused restore wrote %v, %v", files, err)
			}
		})
	}
}

// Rollouts that name themselves or each other as their base are refused at the
// first repeat, however large the limit.
func TestCodexForkCycleIsRefused(t *testing.T) {
	for name, base := range map[string]string{"itself": codexForkThread, "each other": codexForkTwice} {
		home := testutil.PrivateDir(t)
		writeRollout(t, home, codexForkPath(codexForkThread), codexForkOf(codexForkThread, base, 10, codexForkedTurn, codexForkedReply))
		writeRollout(t, home, codexForkPath(codexForkTwice), codexForkOf(codexForkTwice, codexForkThread, 10))
		if _, err := ReadCodexState(home, codexForkThread, 1<<30); err == nil || !strings.Contains(err.Error(), "repeats") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// Rows of other kinds and shapes, at any position after the first, change
// nothing: which turn ended, whether it completed, its instructions, answer
// and restore.
func TestCodexRowsThatDoNotBearOnATurn(t *testing.T) {
	state := codexJournal(codexCompleted, codexSecondStarted, codexErrored, codexThird)
	lines := bytes.SplitAfter(bytes.TrimSuffix(state.Rollout, []byte{'\n'}), []byte{'\n'})
	lines[len(lines)-1] = append(bytes.Clone(lines[len(lines)-1]), '\n')
	wantTurn, wantCompleted, err := EndedCodexTurn(state, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := state.FinalText(1 << 20)
	for _, row := range []string{
		`{"type":"of_a_later_release","payload":["a",{"b":null}]}`,
		`{"type":7,"payload":"text"}`,
		`{"type":"event_msg","payload":{"type":"thread_named","turn_id":5}}`,
		`{"type":"event_msg","payload":{"type":"exec_command_end","call_id":"never-started"}}`,
		`{"type":"response_item","payload":{"type":"later_tool_call","call_id":"unpaired"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"never-started"}}`,
		`{}`,
	} {
		for at := 1; at <= len(lines); at++ {
			with := state
			with.Rollout = bytes.Join(slices.Insert(slices.Clone(lines), at, []byte(row+"\n")), nil)
			if turn, completed, err := EndedCodexTurn(with, 1<<20); err != nil || turn != wantTurn || completed != wantCompleted {
				t.Fatalf("%s at %d: %q, %v, %v", row, at, turn, completed, err)
			}
			if text, err := with.FinalText(1 << 20); err != nil || text != want {
				t.Fatalf("%s at %d: answer %q, %v", row, at, text, err)
			}
			if err := ValidateCodexContinuity(with, fmt.Sprintf("%x", sha256.Sum256([]byte(codexApproved))), 1<<20); err != nil {
				t.Fatalf("%s at %d: %v", row, at, err)
			}
		}
	}
}

// Who started a thread is read from its first row: a person at the terminal,
// Codex itself, or something else, such as a codex exec the agent ran.
func TestCodexRolloutsSayWhoseThreadTheyAre(t *testing.T) {
	home, want := testutil.PrivateDir(t), map[string]CodexThreadKind{}
	for i, tc := range []struct {
		meta string
		kind CodexThreadKind
	}{
		{``, CodexPerson},
		{`,"source":"cli","thread_source":"user"`, CodexPerson},
		{`,"source":"vscode"`, CodexPerson},
		{`,"source":"vscode","thread_source":"user"`, CodexPerson},
		{`,"source":"vscode","thread_source":"subagent"`, CodexSubagent},
		{`,"source":"exec","thread_source":"user"`, CodexOther},
		{`,"source":{"subagent":"review"}`, CodexSubagent},
		{`,"source":{"subagent":{"thread_spawn":{"depth":1}}},"thread_source":"subagent"`, CodexSubagent},
		{`,"source":"cli","thread_source":"subagent"`, CodexSubagent},
		{`,"source":"exec"`, CodexOther},
		{`,"source":"a_later_one"`, CodexOther},
	} {
		thread := fmt.Sprintf("0badc0de-0000-4000-8000-%012d", i)
		want[thread] = tc.kind
		writeRollout(t, home, codexForkPath(thread), []byte(`{"type":"session_meta","payload":{"id":"`+thread+`"`+tc.meta+`}}`+"\n"))
	}
	rollouts, err := CodexRollouts(home)
	if err != nil || len(rollouts) != len(want) {
		t.Fatalf("%+v, %v", rollouts, err)
	}
	for _, rollout := range rollouts {
		kind, known, _, err := ReadCodexThreadKind(home, rollout)
		if err != nil || !known || kind != want[rollout.ThreadID] {
			t.Errorf("%s is of kind %d, %v, %v, want %d", rollout.ThreadID, kind, known, err, want[rollout.ThreadID])
		}
	}
}

// Listing a home stops at its cap rather than leaving threads out.
func TestCodexRolloutsAreCapped(t *testing.T) {
	previous := codexMaxRollouts
	t.Cleanup(func() { codexMaxRollouts = previous })
	home := codexForkedHome(t)
	codexMaxRollouts = 5
	if _, err := CodexRollouts(home); !errors.Is(err, ErrCodexThreads) {
		t.Fatalf("listed past the cap: %v", err)
	}
}

// Whether a thread is in a turn is read from the end of its rollout, however
// much it wrote since that turn started.
func TestCodexLastTurn(t *testing.T) {
	long := `{"type":"response_item","payload":{"text":"` + strings.Repeat("x", 2*codexTailBytes) + `"}}` + "\n"
	for name, tc := range map[string]struct {
		rows    string
		running bool
	}{
		"ended":               {codexForkedTurn + long + codexForkedReply, false},
		"running":             {codexForkedTurn, true},
		"running for long":    {codexForkedReply + codexForkedTurn + long, true},
		"rows after its end":  {codexForkedTurn + codexForkedReply + long, false},
		"an end half written": {codexForkedTurn + codexForkedReply[:40], true},
		"interrupted":         {codexForkedTurn + strings.Replace(codexForkedReply, codexTurnComplete, codexTurnAborted, 1), false},
		"no turn":             {"", false},
	} {
		home := testutil.PrivateDir(t)
		writeRollout(t, home, codexForkPath(codexForkThread), codexForkOf(codexForkThread, nativeThread, 1, tc.rows))
		_, running, _, err := CodexLastTurn(home, CodexRollout{Path: codexForkPath(codexForkThread)}, 1<<20)
		if err != nil || running != tc.running {
			t.Errorf("%s: %v, %v", name, running, err)
		}
	}
}

// A conversation of a session open to remote control is one of Codex's app
// server, as recorded from Codex 0.178.0 with one opened from another device.
func TestCodexAppServerConversationIsAPersons(t *testing.T) {
	const thread = "01a28ee8-0098-7ef2-89ef-20954a69339f"
	data, err := os.ReadFile("testdata/codex/app-server-thread.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	home := testutil.PrivateDir(t)
	writeRollout(t, home, codexForkPath(thread), data)
	kind, known, _, err := ReadCodexThreadKind(home, CodexRollout{ThreadID: thread, Path: codexForkPath(thread)})
	if err != nil || !known || kind != CodexPerson {
		t.Fatalf("kind %d, %v, %v", kind, known, err)
	}
	state, err := ReadCodexState(home, thread, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if turn, completed, err := EndedCodexTurn(state, 1<<20); err != nil || !completed || turn == "" {
		t.Fatalf("ended %q, %v, %v", turn, completed, err)
	}
}

// codexBackPath is the path of the rollout that thread goes on in after a
// person went back in it, at second.
func codexBackPath(thread, id string, second int) string {
	return fmt.Sprintf("sessions/2026/12/19/rollout-2026-12-19T12-00-%02d-%s_%s.jsonl", second, thread, id)
}

// After a person went back, a conversation goes on in the thread's newest
// rollout, whichever was written last. The rollouts that it continues are kept
// with it, and what the person took back is not.
func TestCodexConversationAfterGoingBack(t *testing.T) {
	const once, twice = "0badc0de-0000-4000-8000-00000000000a", "0badc0de-0000-4000-8000-00000000000b"
	first := codexJournal(codexCompleted)
	all := append(bytes.Clone(first.Rollout), codexSecondStarted+codexErrored...)
	turn := func(id string) string {
		return strings.ReplaceAll(codexForkedTurn+codexForkedReply, "turn-fork", id)
	}
	meta := func(base string, end int, rows string) []byte {
		return codexForkOf(nativeThread, base, end, rows)
	}
	afterOnce := meta(nativeThread, len(first.Rollout), turn("turn-once"))
	start := strings.Replace(string(codexForkOf(nativeThread, "", 0)), `,"history_base":{"thread_id":"","end_byte_offset":0}`, "", 1)
	for name, tc := range map[string]struct {
		// second and third are what the thread's later rollouts hold.
		second, third []byte
		// turn is the conversation's last one, and continues what it continues.
		turn      string
		continues []string
	}{
		"once":                     {afterOnce, nil, "turn-once", []string{nativeThread}},
		"once, with no prompt":     {meta(nativeThread, len(first.Rollout), ""), nil, "turn-one", []string{nativeThread}},
		"twice, into the second":   {afterOnce, meta(once, len(afterOnce), turn("turn-twice")), "turn-twice", []string{once, nativeThread}},
		"twice, into the first":    {afterOnce, meta(nativeThread, len(first.Rollout), turn("turn-twice")), "turn-twice", []string{nativeThread}},
		"to the start":             {[]byte(start + turn("turn-new")), nil, "turn-new", nil},
		"to the start, no prompt":  {[]byte(start), nil, "turn-two", nil},
		"its first row unfinished": {[]byte(start[:30]), nil, "turn-two", nil},
	} {
		t.Run(name, func(t *testing.T) {
			home := testutil.PrivateDir(t)
			if tc.third != nil {
				writeRollout(t, home, codexBackPath(nativeThread, twice, 2), tc.third)
			}
			writeRollout(t, home, codexBackPath(nativeThread, once, 1), tc.second)
			writeRollout(t, home, first.Path, all)
			state, err := CaptureCodexState(home, nativeThread, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			var continues []string
			for _, base := range state.Bases {
				continues = append(continues, base.ThreadID)
			}
			ended, err := state.FinalTurn(1 << 20)
			if err != nil || ended != tc.turn || !slices.Equal(continues, tc.continues) {
				t.Fatalf("ends with %s, continues %v, %v", ended, continues, err)
			}
			next := testutil.PrivateDir(t)
			if err = RestoreCodexState(next, state, 1<<20); err != nil {
				t.Fatal(err)
			}
			again, err := CaptureCodexState(next, nativeThread, 1<<20)
			if err != nil || !bytes.Equal(again.Rollout, state.Rollout) || again.Path != state.Path {
				t.Fatalf("restored %s, %v", again.Path, err)
			}
		})
	}
}

// Only a path whose thread and rollout are IDs is a rollout. Nothing else in
// a home is read, and nothing else in a checkpoint is written.
func TestCodexRolloutNamesAreIDs(t *testing.T) {
	const other = "0badc0de-0000-4000-8000-00000000000a"
	good := codexJournal(codexCompleted)
	stem := strings.TrimSuffix(good.Path, ".jsonl")
	for name, path := range map[string]string{
		"no ID after the line":  stem + "_.jsonl",
		"a short ID":            stem + "_0badc0de.jsonl",
		"a long ID":             stem + "_" + other + "0.jsonl",
		"two IDs":               stem + "_" + other + "_" + other + ".jsonl",
		"capitals":              stem + "_" + strings.ToUpper(other) + ".jsonl",
		"dots":                  stem + "_../../../x.jsonl",
		"a directory":           stem + "_" + other + "/x.jsonl",
		"a line break":          stem + "_" + other + ".jsonl\n",
		"outside sessions":      "../" + good.Path,
		"another kind of file":  stem + "_" + other + ".jsonl.zst",
		"a thread that is none": strings.Replace(stem, nativeThread, "x"+nativeThread[1:], 1) + "_" + other + ".jsonl",
	} {
		state := good
		state.Path = path
		home := testutil.PrivateDir(t)
		if err := RestoreCodexState(home, state, 1<<20); err == nil {
			t.Errorf("%s: restored", name)
		}
		if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
			t.Errorf("%s: a refused restore wrote %v, %v", name, files, err)
		}
		if strings.Contains(name, "outside") || strings.Contains(name, "dots") {
			continue
		}
		writeRollout(t, home, path, good.Rollout)
		if rollouts, err := CodexRollouts(home); err != nil || len(rollouts) != 0 {
			t.Errorf("%s: listed %+v, %v", name, rollouts, err)
		}
	}
}

// codexChain writes a conversation in which the person went back n times, each
// into another rollout that continues the one before, and returns its size.
func codexChain(t *testing.T, home string, n int) int64 {
	t.Helper()
	base := codexJournal(codexCompleted)
	writeRollout(t, home, base.Path, base.Rollout)
	size, end, before := int64(len(base.Rollout)), len(base.Rollout), nativeThread
	for i := range n {
		id := fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
		rows := fmt.Appendf(nil, `{"type":"session_meta","payload":{"id":%q,"cli_version":"0.178.0","cwd":"/workspace",`+
			`"source":"cli","history_base":{"thread_id":%q,"end_byte_offset":%d}}}`+"\n%s%s",
			nativeThread, before, end, codexForkedTurn, codexForkedReply)
		at := time.Date(2026, 12, 19, 12, 0, 1, 0, time.UTC).Add(time.Duration(i) * time.Second)
		writeRollout(t, home, "sessions/2026/12/19/rollout-"+at.Format("2006-01-02T15-04-05")+
			"-"+nativeThread+"_"+id+".jsonl", rows)
		size, end, before = size+int64(len(rows)), len(rows), id
	}
	return size
}

// However often the person goes back, only the conversation's size bounds what
// a stop keeps and a resume restores.
func TestCodexKeepsALongChainOfRollouts(t *testing.T) {
	home, next := testutil.PrivateDir(t), testutil.PrivateDir(t)
	size := codexChain(t, home, 300)
	state, err := CaptureCodexState(home, nativeThread, size)
	if err != nil || len(state.Bases) != 300 {
		t.Fatalf("captured %d rollouts, %v", len(state.Bases), err)
	}
	if err = RestoreCodexState(next, state, size); err != nil {
		t.Fatal(err)
	}
	if again, err := CaptureCodexState(next, nativeThread, size); err != nil || len(again.Bases) != 300 {
		t.Fatalf("restored %d rollouts, %v", len(again.Bases), err)
	}
	previous := codexMaxBases
	t.Cleanup(func() { codexMaxBases = previous })
	for _, limit := range []struct {
		bases int
		bytes int64
	}{{previous, size - 1}, {299, size}} {
		codexMaxBases = limit.bases
		if _, err = CaptureCodexState(home, nativeThread, limit.bytes); !errors.Is(err, ErrStateTooLarge) ||
			!errors.Is(err, ErrStateRefused) {
			t.Fatalf("over %+v: %v", limit, err)
		}
		if err = RestoreCodexState(testutil.PrivateDir(t), state, limit.bytes); err == nil {
			t.Fatalf("restored over %+v", limit)
		}
	}
}

// Rollouts that a thread skips, because nothing was prompted in them, count
// towards the limit, so reading them can't take long.
func TestCodexSkippedRolloutsCountTowardsTheLimit(t *testing.T) {
	home := testutil.PrivateDir(t)
	base := codexJournal(codexCompleted)
	writeRollout(t, home, base.Path, base.Rollout)
	for i := range 4 {
		writeRollout(t, home, fmt.Sprintf("sessions/2026/12/19/rollout-2026-12-19T13-00-0%d-%s_%08x-0000-4000-8000-000000000000.jsonl",
			i, nativeThread, i+1), bytes.Repeat([]byte("\n"), 1000))
	}
	if _, err := ReadCodexState(home, nativeThread, int64(len(base.Rollout))+4000); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCodexState(home, nativeThread, int64(len(base.Rollout))+3999); !errors.Is(err, ErrStateTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
}
