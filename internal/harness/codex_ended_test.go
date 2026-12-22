package harness

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

const codexApproved = "Only the fixture is approved."

// The rows Codex 0.178.0 writes around a turn, recorded from the pinned client
// against a loopback provider and reduced to the fields Sproozi reads.
const (
	codexMetaRow = `{"type":"session_meta","payload":{"id":"` + nativeThread + `","cli_version":"0.178.0","cwd":"/workspace"}}` + "\n"
	// codexContext is what the first model turn writes before its prompt.
	codexContext = `{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` +
		codexApproved + `"}]}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context></environment_context>"}]}}
{"type":"turn_context","payload":{"turn_id":"turn-one"}}
`
	codexCompleted = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-one"}}
` + codexContext + `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"first"}]}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"FIRST_ANSWER"}]}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-one","last_agent_message":"FIRST_ANSWER"}}
`
	codexSecondStarted = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-two"}}
{"type":"turn_context","payload":{"turn_id":"turn-two"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"second"}]}}
`
	codexErrored = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-two","last_agent_message":null,` +
		`"error":{"message":"exceeded retry limit, last status: 429 Too Many Requests","codex_error_info":{"response_too_many_failed_attempts":{"http_status_code":429}}}}}
`
	codexAbortNote = `{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<turn_aborted>\nThe previous turn was interrupted on purpose.\n</turn_aborted>"}]}}
`
	codexAborted = codexAbortNote + `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-two","reason":"interrupted"}}
`
	codexToolCall = `{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"call-one","name":"exec"}}
`
	codexToolAborted = `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call-one","output":"aborted by user after 3.3s"}}
`
	codexThird = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-three"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-three","last_agent_message":"THIRD_ANSWER"}}
`
	// codexShell is a "!" command the user ran: its own turn, with no model
	// call and so no turn context or instructions.
	codexShell = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-shell"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_shell_command>\n<command>\nls\n</command>\n</user_shell_command>"}]}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-shell","last_agent_message":null}}
`
)

func codexJournal(rows ...string) CodexState {
	state := completedNativeState()
	state.Rollout = []byte(codexMetaRow + strings.Join(rows, ""))
	return state
}

// captureAndRestore takes state through what a stop and a resume do with it:
// capture from the stopped home, the continuity check, and a restore.
func captureAndRestore(t *testing.T, state CodexState) error {
	t.Helper()
	home := writeJournal(t, state.Path, state.Rollout)
	captured, err := CaptureCodexState(home, nativeThread, 1<<20)
	if err != nil {
		return err
	}
	if err = ValidateCodexContinuity(captured, 1<<20); err != nil {
		return err
	}
	destination := testutil.PrivateDir(t)
	if err = RestoreCodexState(destination, captured, 1<<20); err != nil {
		return err
	}
	again, err := CaptureCodexState(destination, nativeThread, 1<<20)
	if err == nil && string(again.Rollout) != string(state.Rollout) {
		t.Fatalf("the conversation changed from %s to %s in %s", state.Rollout, again.Rollout, filepath.Base(destination))
	}
	return err
}

// A final turn the journal records as ended is a conversation a stop keeps,
// however it ended: the pinned Codex resumes each of these.
func TestCodexKeepsAConversationWhoseFinalTurnEnded(t *testing.T) {
	for name, state := range map[string]CodexState{
		"completed":                      codexJournal(codexCompleted),
		"provider error on a later turn": codexJournal(codexCompleted, codexSecondStarted, codexErrored),
		"provider error on the only turn": codexJournal(strings.ReplaceAll(codexSecondStarted, `{"type":"turn_context"`,
			strings.TrimSpace(codexContext)+"\n"+`{"type":"turn_context"`), codexErrored),
		"interrupted":                  codexJournal(codexCompleted, codexSecondStarted, codexAborted),
		"interrupted during a tool":    codexJournal(codexCompleted, codexSecondStarted, codexToolCall, codexToolAborted, codexAborted),
		"shell command after a turn":   codexJournal(codexCompleted, codexShell),
		"shell command and no turn":    codexJournal(codexShell),
		"shell command, then a turn":   codexJournal(codexShell, codexCompleted),
		"interrupted shell, no turn":   codexJournal(strings.Split(codexShell, `{"type":"event_msg","payload":{"type":"task_complete"`)[0], strings.ReplaceAll(codexAborted, "turn-two", "turn-shell")),
		"completed after an error":     codexJournal(codexCompleted, codexSecondStarted, codexErrored, codexThird),
		"an abort that names no turn":  codexJournal(codexCompleted, codexSecondStarted, strings.ReplaceAll(codexAborted, `"turn_id":"turn-two",`, ""), codexThird),
		"a cut-off row after an abort": codexJournal(codexCompleted, codexSecondStarted, codexAborted, `{"type":"event_msg","payl`),
	} {
		if name == "a cut-off row after an abort" {
			// Capture leaves the unfinished row out, so it compares the rest.
			home := writeJournal(t, state.Path, state.Rollout)
			captured, err := CaptureCodexState(home, nativeThread, 1<<20)
			if err != nil || !strings.HasSuffix(string(captured.Rollout), codexAborted) {
				t.Errorf("%s: %q, %v", name, captured.Rollout, err)
			}
			continue
		}
		t.Run(name, func(t *testing.T) {
			if err := captureAndRestore(t, state); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Only a row Codex writes when a turn ends makes it ended. Everything else
// leaves the turn running, so a stop waits for it and capture refuses it.
func TestCodexTurnWithoutAnEndIsNotKept(t *testing.T) {
	for name, state := range map[string]CodexState{
		"running":                   codexJournal(codexCompleted, codexSecondStarted),
		"running a tool":            codexJournal(codexCompleted, codexSecondStarted, codexToolCall),
		"running after an error":    codexJournal(codexSecondStarted, codexErrored, strings.ReplaceAll(codexSecondStarted, "turn-two", "turn-three")),
		"running after an abort":    codexJournal(codexSecondStarted, codexAborted, strings.ReplaceAll(codexSecondStarted, "turn-two", "turn-three")),
		"abort note without an end": codexJournal(codexCompleted, codexSecondStarted, codexAbortNote),
		"abort of another turn":     codexJournal(codexCompleted, codexSecondStarted, strings.ReplaceAll(codexAborted, "turn-two", "turn-one")),
		"abort that names no turn":  codexJournal(codexCompleted, codexSecondStarted, strings.ReplaceAll(codexAborted, `"turn_id":"turn-two",`, "")),
		"unknown event":             codexJournal(codexCompleted, codexSecondStarted, `{"type":"event_msg","payload":{"type":"turn_paused","turn_id":"turn-two"}}`+"\n"),
		"cut-off end":               codexJournal(codexCompleted, codexSecondStarted, strings.TrimSuffix(codexErrored, "}\n")),
		"tool with no result":       codexJournal(codexCompleted, codexSecondStarted, codexToolCall, codexErrored),
		"no turn":                   codexJournal(),
	} {
		t.Run(name, func(t *testing.T) {
			if err := captureAndRestore(t, state); err == nil {
				t.Fatal("kept a conversation that cannot be a stop boundary")
			}
		})
	}
}

// A conversation that an app started holds the app's instructions. It is kept
// like any other, and the launch that resumes it supplies the approved ones.
func TestCodexConversationWithoutTheApprovedInstructions(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(codexApproved)))
	other := strings.ReplaceAll(codexCompleted, codexApproved, "The app's instructions.")
	for name, tc := range map[string]struct {
		state CodexState
		holds bool
	}{
		"approved":                {codexJournal(codexCompleted), true},
		"commands alone":          {codexJournal(codexShell), true},
		"commands, then a turn":   {codexJournal(codexShell, codexCompleted), true},
		"an app's":                {codexJournal(other), false},
		"commands, then an app's": {codexJournal(codexShell, other), false},
		"none":                    {codexJournal(strings.ReplaceAll(codexCompleted, codexContext, "")), false},
		"approved too late":       {codexJournal(other, strings.SplitAfter(codexContext, "\n")[0]), false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := captureAndRestore(t, tc.state); err != nil {
				t.Fatalf("not kept: %v", err)
			}
			if holds := CodexHoldsInstructions(tc.state, digest); holds != tc.holds {
				t.Fatalf("holds the approved instructions: %v, want %v", holds, tc.holds)
			}
		})
	}
}

// A call without an ID can never be matched with a result, so a stop doesn't wait
// for one.
func TestCodexCallWithoutAnIDIsRefusedForGood(t *testing.T) {
	const event = `{"type":"event_msg","payload":{"type":"exec_command_begin"}}` + "\n"
	for name, row := range map[string]string{
		"call": strings.Replace(codexToolCall, `"call_id":"call-one",`, "", 1), "activity": event} {
		state := codexJournal(codexSecondStarted, row, codexErrored)
		if err := ValidateCodexContinuity(state, 1<<20); !errors.Is(err, ErrStateRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCodexRequirementsSetTheInstructionsAlone(t *testing.T) {
	got := string(CodexRequirements("Say \"hi\".\nC:\\x\x7f é"))
	want := `additional_developer_instructions = "Say \"hi\".\nC:\\x\u007f é"` + "\n"
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

// The result of a conversation whose last turn failed is its last completed
// answer, never an answer the failed turn did not give.
func TestCodexFinalTextIsTheLastCompletedAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		state CodexState
		want  string
	}{
		"errored after an answer":     {codexJournal(codexCompleted, codexSecondStarted, codexErrored), "FIRST_ANSWER"},
		"interrupted after an answer": {codexJournal(codexCompleted, codexSecondStarted, codexAborted), "FIRST_ANSWER"},
		"errored with no answer":      {codexJournal(codexSecondStarted, codexErrored), ""},
	} {
		t.Run(name, func(t *testing.T) {
			if text, err := tc.state.FinalText(1 << 20); err != nil || text != tc.want {
				t.Fatalf("final text %q, %v; want %q", text, err, tc.want)
			}
		})
	}
}
