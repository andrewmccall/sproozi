package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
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
			c := stockSessionOf(t, "codex", binary)
			root := testutil.PrivateDir(t)
			homes := make([]string, 3)
			for i := range homes {
				homes[i] = filepath.Join(root, fmt.Sprint(i), "home")
				if err := os.MkdirAll(homes[i], 0o700); err != nil {
					t.Fatal(err)
				}
			}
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

func stockWord(word string) string { return "remember heron-" + word + "-415." }

// goBack takes back the last prompt, and clears it from the composer.
func (c stockSession) goBack(t *testing.T, v stockVisit) {
	t.Helper()
	rollouts := func() int {
		names, _ := filepath.Glob(filepath.Join(v.home, c.journals))
		return len(names)
	}
	before := rollouts()
	for _, key := range []string{"\x1b", "\x1b", "\r"} {
		waitQuiet(t, v.s.native)
		v.press(key)
	}
	if !testutil.Eventually(20*time.Second, func() bool { return rollouts() > before }) {
		t.Fatal("Codex didn't go back")
	}
	waitQuiet(t, v.s.native)
	v.press("\x15")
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
	if err = state.Restore(next, workspace, 8<<20); err != nil {
		t.Fatal(err)
	}
	return r.ThreadID
}
