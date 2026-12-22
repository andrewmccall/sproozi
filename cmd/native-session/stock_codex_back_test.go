package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
)

// stockBack is the step that takes back the last prompt.
const stockBack = "back"

// A person goes back with Esc Esc and Enter, which takes back their last
// prompt and all that followed. Codex continues the conversation in another
// rollout of the same thread. A stop keeps the conversation as the person left
// it, and Codex resumes it. A word that starts with "/" is a command, and any
// other step a prompt.
func TestStockCodexStopsAfterGoingBack(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	for name, tc := range map[string]struct{ steps, keeps string }{
		"once":                         {"ONE TWO back THREE", "ONE THREE"},
		"twice":                        {"ONE TWO back THREE back FOUR", "ONE FOUR"},
		"twice in a row":               {"ONE TWO THREE back back FOUR", "ONE FOUR"},
		"with no prompt after it":      {"ONE TWO back", "ONE"},
		"to the start":                 {"ONE TWO back back THREE", "THREE"},
		"to the start, with no prompt": {"ONE back", "ONE"},
		"in a fork":                    {"ONE /fork TWO back THREE", "ONE THREE"},
		"past a fork":                  {"ONE TWO /fork THREE back back FOUR", "ONE FOUR"},
		"and then a fork":              {"ONE TWO back /fork THREE", "ONE THREE"},
		"and then /new":                {"ONE TWO back /new THREE", "THREE"},
	} {
		t.Run(name, func(t *testing.T) {
			c := stockSessionOf(t, "codex", binary, respond{})
			homes := stockHomes(t, 3)
			v := c.visit(t, homes[0], "")
			for step := range strings.FieldsSeq(tc.steps) {
				switch {
				case step == stockBack:
					c.goBack(t, v)
				case strings.HasPrefix(step, "/"):
					v.enter(t, step)
				default:
					c.turnOver(t, v, stockWord(step))
				}
			}
			thread := c.movesTo(t, v, homes[1])
			resumed := c.visit(t, homes[1], thread)
			c.turnOver(t, resumed, stockResumedPrompt)
			request := c.resumed()
			for _, word := range []string{"ONE", "TWO", "THREE", "FOUR"} {
				want := strings.Contains(" "+tc.keeps+" ", " "+word+" ")
				if strings.Contains(request, stockWord(word)) != want {
					t.Errorf("the resumed model request has %s: %v, want %v", word, !want, want)
				}
			}
			if t.Failed() {
				c.logRollouts(t, homes[0], thread)
			}
			// Back again, in the resumed visit.
			c.goBack(t, resumed)
			c.turnOver(t, resumed, stockWord("FIVE"))
			c.movesTo(t, resumed, homes[2])
			again := c.visit(t, homes[2], thread)
			// The kept rollouts still hold the resumed prompt that was taken back,
			// so ask the provider whether this one arrived.
			arrived := func() bool { return strings.Contains(c.resumed(), stockWord("FIVE")) }
			for try := 0; try < 3 && !arrived(); try++ {
				again.submit(t, stockResumedPrompt)
				testutil.Eventually(20*time.Second, arrived)
			}
			if request = c.resumed(); !arrived() || strings.Count(request, stockResumedPrompt) != 1 {
				t.Error("the second resume lacks what followed going back, or has what was taken back")
			}
		})
	}
}

// A deadline during a turn that follows going back keeps the conversation as
// the person left it, with the cut turn and without what they took back.
func TestStockCodexDeadlineAfterGoingBack(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	started := filepath.Join(testutil.PrivateDir(t), "started")
	answer := respond{tool: &stockTool{"touch " + started + "; sleep 600"}}
	c := stockSessionOf(t, "codex", binary, answer)
	homes := stockHomes(t, 3)
	v := c.visit(t, homes[0], "")
	c.turnOver(t, v, stockFirstPrompt)
	c.turnOver(t, v, stockWord("TWO"))
	c.goBack(t, v)
	c.startTurn(t, v, answer, started)
	state, thread := saveAtDeadline(t, v, homes[1])
	if state.Interrupted() == "" {
		t.Fatal("the cut turn was not saved as interrupted")
	}

	v = resumeStock(t, c, homes[1], thread)
	waitQuiet(t, v.s.native)
	if r := v.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread {
		t.Fatalf("stop of the resumed visit: %+v", r)
	}
	kept := capture(t, v.s, homes[1], thread, harness.UnendedTurn(state.Interrupted()))
	if err := savedsession.WriteConversation(homes[2], kept); err != nil {
		t.Fatal(err)
	}
	v = resumeStock(t, c, homes[2], thread)
	c.turnOver(t, v, stockResumedPrompt)
	for text, want := range map[string]bool{stockFirstPrompt: true, stockSecondPrompt: true, stockWord("TWO"): false} {
		if strings.Contains(c.resumed(), text) != want {
			t.Errorf("the resumed model request has %q: %v, want %v", text, !want, want)
		}
	}
}

// Each time the person goes back adds a rollout to those that the conversation
// continues. However many there are, a stop keeps it and Codex resumes it.
func TestStockCodexStopsAfterGoingBackManyTimes(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	const times = 66
	c := stockSessionOf(t, "codex", binary, respond{})
	homes := stockHomes(t, 3)
	first := c.visit(t, homes[0], "")
	c.turnOver(t, first, stockWord("ONE"))
	thread := c.movesTo(t, first, homes[1])
	goBackOften(t, binary, first.s.config.Options, homes[1], thread, times)

	second := c.visit(t, homes[1], thread)
	c.turnOver(t, second, stockWord("TWO"))
	if kept := c.movesTo(t, second, homes[2]); kept != thread {
		t.Fatalf("kept %s, want %s", kept, thread)
	}
	state, err := harness.CaptureCodexState(homes[2], thread, 8<<20)
	if err != nil || len(state.Bases) != times {
		t.Fatalf("the conversation continues %d rollouts, want %d: %v", len(state.Bases), times, err)
	}
	c.turnOver(t, c.visit(t, homes[2], thread), stockResumedPrompt)
	request := c.resumed()
	for _, word := range []string{"ONE", "KEPT1", fmt.Sprint("KEPT", times), "TWO"} {
		if !strings.Contains(request, stockWord(word)) {
			t.Errorf("the resumed model request lacks %s", word)
		}
	}
	if strings.Contains(request, "heron-GONE") {
		t.Error("the resumed model request has what was taken back")
	}
}

// goBackOften takes back a prompt times over in thread and prompts again, as a
// client of Codex's app server.
func goBackOften(t *testing.T, binary string, options []string, home, thread string, times int) {
	t.Helper()
	args := []string{"app-server"}
	for _, option := range options {
		args = append(args, "-c", option)
	}
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = workspace
	cmd.Env = []string{"CODEX_HOME=" + home, "HOME=" + filepath.Dir(home), "FIXTURE_KEY=fixture",
		"PATH=" + os.Getenv("PATH")}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	stuck := time.AfterFunc(3*time.Minute, func() { _ = cmd.Process.Kill() })
	defer stuck.Stop()
	write, read, id := json.NewEncoder(in), json.NewDecoder(out), 0
	// call returns the ID of the turn that its answer names, once method's
	// answer and, if set, the notification until arrived.
	call := func(method, until string, params map[string]any) string {
		t.Helper()
		id++
		if err := write.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var turn string
		for answered := false; !answered || until != ""; {
			var m struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Error  json.RawMessage `json:"error"`
				Result struct {
					Turn struct {
						ID string `json:"id"`
					} `json:"turn"`
				} `json:"result"`
			}
			if err := read.Decode(&m); err != nil || m.ID == id && m.Error != nil {
				t.Fatalf("%s: %s %v", method, m.Error, err)
			}
			if m.Method == until {
				until = ""
			}
			if m.Method == "" && m.ID == id {
				answered, turn = true, m.Result.Turn.ID
			}
		}
		return turn
	}
	call("initialize", "", map[string]any{"clientInfo": map[string]any{stockName: "fixture", "version": "1"},
		"capabilities": map[string]any{codexExperimental: true}})
	if err = write.Encode(map[string]any{"method": codexInitialized}); err != nil {
		t.Fatal(err)
	}
	call("thread/resume", "", map[string]any{"threadId": thread})
	prompt := func(word string) string {
		return call("turn/start", "turn/completed", map[string]any{"threadId": thread,
			"input": []any{map[string]any{"type": "text", "text": stockWord(word)}}})
	}
	for i := 1; i <= times; i++ {
		call("thread/revert", "", map[string]any{"threadId": thread, "beforeTurnId": prompt(fmt.Sprint("GONE", i))})
		prompt(fmt.Sprint("KEPT", i))
	}
}

func stockWord(word string) string { return "remember heron-" + word + "-415." }

// logRollouts shows what each rollout in home holds, to tell a wrong choice by
// the stop from keys that the client took differently.
func (c stockSession) logRollouts(t *testing.T, home, kept string) {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(home, c.journals))
	for _, name := range names {
		data, _ := os.ReadFile(name)
		first, _, _ := strings.Cut(string(data), "\n")
		var words []string
		for _, word := range []string{"ONE", "TWO", "THREE", "FOUR"} {
			words = append(words, fmt.Sprintf("%s:%d", word, strings.Count(string(data), stockWord(word))))
		}
		t.Logf("kept %s; %s %v\n%.700s", kept, filepath.Base(name), words, first)
	}
}

// goBack takes back the last prompt, and clears it from the composer. Each key
// waits for what the one before it shows, because a quiet terminal may belong to
// a client that hasn't read that key yet.
func (c stockSession) goBack(t *testing.T, v stockVisit) {
	t.Helper()
	for _, step := range []struct{ key, shows string }{
		{"\x1b", "\x1b[1mesc\x1b[22m"}, // "esc again to edit previous message"
		{"\x1b", "T R A N S C R I P T"},
		{"\r", "Conversation reverted to "},
		{"\x15", "Ask Codex to do anything"},
	} {
		waitQuiet(t, v.s.native)
		from := v.s.native.Offset()
		v.press(step.key)
		if !testutil.Eventually(60*time.Second, func() bool {
			return strings.Contains(string(v.s.native.Since(from)), step.shows)
		}) {
			t.Fatalf("Codex didn't go back: after %q it drew %q, not %q", step.key, v.s.native.Since(from), step.shows)
		}
	}
}

// movesTo stops v and restores what the stop kept into next, as a resume or a
// move does.
func (c stockSession) movesTo(t *testing.T, v stockVisit, next string) string {
	t.Helper()
	r := stopAsked(v.s)
	if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" || r.ThreadID == "" || r.Turnless {
		t.Fatalf("stop: %+v", r)
	}
	state, err := c.capture(v.home, r.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if turn, err := state.FinalTurn(8 << 20); err != nil || turn != r.TurnID {
		t.Fatalf("captured turn %q, %v; the stop reported %q", turn, err, r.TurnID)
	}
	if err = savedsession.WriteConversation(next, state); err != nil {
		t.Fatal(err)
	}
	return r.ThreadID
}
