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

// A rollout that names itself as its base ends in a refusal, not a loop.
func TestCodexForkOfItselfIsRefused(t *testing.T) {
	home := testutil.PrivateDir(t)
	writeRollout(t, home, codexForkPath(codexForkThread), codexForkOf(codexForkThread, codexForkThread, 10, codexForkedTurn, codexForkedReply))
	if _, err := CaptureCodexState(home, codexForkThread, 1<<20); err == nil {
		t.Fatal("captured")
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
		if rollout.Kind != want[rollout.ThreadID] {
			t.Errorf("%s is of kind %d, want %d", rollout.ThreadID, rollout.Kind, want[rollout.ThreadID])
		}
	}
}
