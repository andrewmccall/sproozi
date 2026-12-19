package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const stockThirdPrompt = "STOCK_THIRD remember amber-heron-415."

// stockCommand is what a person types between two prompts.
type stockCommand struct {
	// typed holds the commands, each submitted once the client drew the one
	// before. "!" opens a shell command and "\r" alone confirms a dialog.
	typed []string
	// moves: the next prompt goes to a conversation without the first one.
	moves bool
	// forgets: the resumed conversation need not repeat the first prompt.
	forgets bool
}

// stockCommands are the ordinary commands of each client.
var stockCommands = map[string][]stockCommand{
	"claude": {{typed: []string{"/context"}}, {typed: []string{"/rename probe"}},
		{typed: []string{"/model claude-opus-5-5"}}, {typed: []string{"/login"}},
		{typed: []string{"/effort low"}}, {typed: []string{"/memory"}},
		{typed: []string{"/export x.txt"}}, {typed: []string{"/rewind"}}, {typed: []string{"!echo hi"}},
		{typed: []string{"/compact"}, forgets: true}, {typed: []string{"/branch"}}, {typed: []string{"/clear"}, moves: true},
		{typed: []string{"/clear", "/resume", "\r"}}},
	"copilot": {{typed: []string{"/model gpt-6.1-sol"}}, {typed: []string{"/rename probe"}}, {typed: []string{"/session"}},
		{typed: []string{"/rewind"}}, {typed: []string{"!echo hi"}}, {typed: []string{"/compact"}, forgets: true},
		{typed: []string{"/fork"}}, {typed: []string{"/clear"}, moves: true}, {typed: []string{"/new"}, moves: true}},
	"codex": {{typed: []string{"/model"}}, {typed: []string{"/rename probe"}}, {typed: []string{"/status"}},
		{typed: []string{"!echo hi"}}, {typed: []string{"/compact"}, forgets: true}, {typed: []string{"/fork"}},
		{typed: []string{"/clear"}, moves: true}, {typed: []string{"/new"}, moves: true},
		{typed: []string{"/new", "/resume", "\r"}}},
}

// stockSession is one client's visits against one model.
type stockSession struct {
	kind    harness.NativeKind
	visit   func(t *testing.T, home, thread string) stockVisit
	capture func(home, thread string) (harness.ConversationState, error)
	// ended is nil once the client recorded the end of its last turn.
	ended func(s *server) error
	// resumed is the model request of the resumed prompt.
	resumed func() string
	// asked reports that the second prompt reached the model.
	asked func() bool
	// journals is the glob, under a home, of its conversations' journals.
	journals string
}

func stockEnded(s *server) error {
	_, _, err := s.observeNativeTurn()
	return err
}

// stockSessionOf is the client name's visits against a model that answers the
// second prompt with second.
func stockSessionOf(t *testing.T, name, binary string, second respond) stockSession {
	t.Helper()
	clients := stockClients(t)
	if client, ok := clients[name]; ok {
		m := newStockModel(t, second)
		ended := stockEnded
		if name == "copilot" {
			// The supervisor counts no typed input as settled before a stop.
			ended = func(s *server) error {
				state, err := harness.ReadCopilotState(copilotHome, s.copilotSession(), 8<<20)
				if err == nil {
					_, _, err = harness.EndedCopilotTurn(state, 8<<20)
				}
				return err
			}
		}
		return stockSession{kind: client.kind, journals: client.journal, capture: client.capture, ended: ended,
			asked: func() bool {
				asked, _ := m.requests()
				return asked != 0
			},
			visit: func(t *testing.T, home, thread string) stockVisit { return client.visit(t, binary, m, home, thread) },
			resumed: func() string {
				_, request := m.requests()
				return request
			}}
	}
	previous := codexHome
	t.Cleanup(func() { codexHome = previous })
	p := newStockProvider(t, func(w http.ResponseWriter, r *http.Request) { answerCodex(w, r, second) })
	return stockSession{kind: harness.NativeCodex, journals: "sessions/*/*/*/*.jsonl", ended: stockEnded,
		asked: func() bool { return len(p.second) != 0 },
		visit: func(t *testing.T, home, thread string) stockVisit {
			codexHome = home
			s, press := stockCodexVisit(t, binary, p, home, workspace, thread, "")
			return stockVisit{s: s, home: home, press: press}
		},
		capture: func(home, thread string) (harness.ConversationState, error) {
			return harness.CaptureCodexState(home, thread, 8<<20)
		},
		resumed: func() string {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.resumed
		}}
}

// wrote reports that a journal of the visit's home has text.
func (c stockSession) wrote(v stockVisit, text string) bool {
	names, _ := filepath.Glob(filepath.Join(v.home, c.journals))
	return slices.ContainsFunc(names, func(name string) bool {
		data, _ := os.ReadFile(name)
		return strings.Contains(string(data), text)
	})
}

// turnOver submits prompt and waits until its turn is recorded as over. A
// client still drawing its start can lose what is typed, so a prompt that
// reached no journal is typed again.
func (c stockSession) turnOver(t *testing.T, v stockVisit, prompt string) {
	t.Helper()
	written := func() bool { return c.wrote(v, prompt) }
	for try := 0; !written(); try++ {
		if try == 3 {
			t.Fatalf("%q reached no journal", prompt)
		}
		v.submit(t, prompt)
		testutil.Eventually(20*time.Second, written)
	}
	if !testutil.Eventually(60*time.Second, func() bool {
		return c.ended(v.s) == nil
	}) {
		t.Fatalf("the turn of %q did not end", prompt)
	}
}

// enter submits command, each part once the terminal is quiet. "!" is a key of
// its own, which changes how the rest is read.
func (v stockVisit) enter(t *testing.T, command string) {
	t.Helper()
	parts := []string{pasted(command), "\r"}
	if shell, ok := strings.CutPrefix(command, "!"); ok {
		parts = []string{"!", pasted(shell), "\r"}
	} else if command == "\r" {
		parts = parts[1:]
	}
	for _, part := range parts {
		waitQuiet(t, v.s.native)
		v.press(part)
	}
	waitQuiet(t, v.s.native)
}

// Whatever ordinary command a person typed after a turn, and whether or not
// they prompted again, the stop finishes, keeps the conversation they were in
// and the client resumes it in a fresh home. A dialog the command opened is
// left open when no prompt follows. A client update that records a command
// another way fails here rather than trapping a session.
func TestStockClientsStopAfterAnyCommand(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	for name, commands := range stockCommands {
		binary, err := exec.LookPath(name)
		if err != nil {
			t.Logf("stock %s not installed", name)
			continue
		}
		for _, command := range commands {
			for _, prompted := range []bool{false, true} {
				title := name + "/" +
					strings.NewReplacer("/", "", " ", "-", "\r", "enter").Replace(strings.Join(command.typed, "+"))
				if prompted {
					title += "/prompt"
				}
				t.Run(title, func(t *testing.T) {
					stopAfterCommand(t, stockSessionOf(t, name, binary, respond{}), command, prompted)
				})
			}
		}
	}
}

func stopAfterCommand(t *testing.T, c stockSession, command stockCommand, prompted bool) {
	root := testutil.PrivateDir(t)
	home, next := filepath.Join(root, "one", "home"), filepath.Join(root, "two", "home")
	for _, dir := range []string{home, next} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	v := c.visit(t, home, "")
	c.turnOver(t, v, stockFirstPrompt)
	for _, typed := range command.typed {
		v.enter(t, typed)
	}
	if prompted {
		// Esc closes what the command opened; with nothing open it does nothing.
		v.press("\x1b")
		c.turnOver(t, v, stockThirdPrompt)
	}
	r := v.s.quiesce()
	if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" || r.ThreadID == "" || r.Turnless {
		t.Fatalf("stop: %+v", r)
	}
	state, err := c.capture(home, r.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if turn, err := state.FinalTurn(8 << 20); err != nil || turn != r.TurnID {
		t.Fatalf("captured turn %q, %v; the stop reported %q", turn, err, r.TurnID)
	}
	if text, err := state.FinalText(8 << 20); err != nil || text != "STOCK_ANSWER" {
		t.Fatalf("captured answer %q, %v", text, err)
	}
	if err = state.Restore(next, workspace, 8<<20); err != nil {
		t.Fatal(err)
	}

	resumed := c.visit(t, next, r.ThreadID)
	c.turnOver(t, resumed, stockResumedPrompt)
	request := c.resumed()
	wants := map[string]bool{"STOCK_ANSWER": true}
	if prompted {
		wants[stockThirdPrompt] = true
	}
	if moved := prompted && command.moves; moved || !command.forgets {
		wants[stockFirstPrompt] = !moved
	}
	for text, want := range wants {
		if strings.Contains(request, text) != want {
			t.Errorf("the resumed model request has %q: %v, want %v", text, !want, want)
		}
	}
	if r = resumed.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" {
		t.Fatalf("stop of the resumed visit: %+v", r)
	}
}

// Claude Code names its status record by its own process, which is the one the
// supervisor started.
func TestStockClaudeStatusRecordIsTheSupervisedProcess(t *testing.T) {
	client := stockClients(t)["claude"]
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("stock Claude Code not installed")
	}
	v := client.visit(t, binary, newStockModel(t, respond{}), testutil.PrivateDir(t), "")
	if !testutil.Eventually(60*time.Second, func() bool {
		_, found, err := v.s.claudeStatus()
		return found && err == nil
	}) {
		t.Fatal("no status record names the supervised process")
	}
}

// A "!" command that still runs is unfinished work: the stop waits for it and
// leaves it alone.
func TestStockClientsAreNotStoppedDuringAShellCommand(t *testing.T) {
	boundQuiesce(t, 8*time.Second)
	for name := range stockCommands {
		t.Run(name, func(t *testing.T) {
			binary, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("stock %s not installed", name)
			}
			c := stockSessionOf(t, name, binary, respond{})
			v := c.visit(t, testutil.PrivateDir(t), "")
			c.turnOver(t, v, stockFirstPrompt)
			// Its clock keeps the terminal from going quiet.
			for _, part := range []string{"!", "sleep 600", "\r"} {
				waitQuiet(t, v.s.native)
				v.press(part)
			}
			if r := v.s.quiesce(); r.State != harness.NativeStopping || r.Waiting == "" || r.Error != "" {
				t.Fatalf("stop during a shell command: %+v", r)
			}
			select {
			case <-v.s.native.Done():
				t.Fatal("the stop ended the client during a shell command")
			default:
			}
		})
	}
}
