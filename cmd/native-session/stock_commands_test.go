package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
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
		{typed: []string{"/clear", "/resume", "\r"}}, {typed: []string{"/background"}}},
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
	// over is what the client writes to its terminal once its screen shows that
	// the turn ended, or empty. Its journal can say so earlier, and a key pressed
	// in between still belongs to the turn.
	over string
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
		over:  "\x1b]7501;state=done",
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
	from := v.s.native.Offset()
	for try := 0; !written(); try++ {
		if try == 3 {
			t.Fatalf("%q reached no journal", prompt)
		}
		v.submit(t, prompt)
		testutil.Eventually(20*time.Second, written)
	}
	if !testutil.Eventually(60*time.Second, func() bool {
		return c.ended(v.s) == nil && bytes.Contains(v.s.native.Since(from), []byte(c.over))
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
// left open when no prompt follows: only Claude Code's would hold the stop, so
// the supervisor reports it until the person closes it. A client update that records a command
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
	if record, found, _ := v.s.claudeStatus(); found && record.Status == claudeStatusWaiting {
		if prompted {
			t.Fatal("a dialog is still open after the prompt")
		}
		// The supervisor says so before a stop begins, and the person, who
		// still has their input, closes it.
		if r := v.s.status(); r.State != harness.NativeActive || !strings.Contains(r.Waiting, "dialog") {
			t.Fatalf("status with an open dialog: %+v", r)
		}
		if !testutil.Eventually(20*time.Second, func() bool {
			v.press("\x1b")
			waitQuiet(t, v.s.native)
			return v.s.status().Waiting == ""
		}) {
			t.Fatal("the dialog did not close")
		}
	}
	r := stopAsked(v.s)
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
	if err = savedsession.WriteConversation(next, state); err != nil {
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

// stopHeld stops v, whose client must be left running, with a reason that
// holds reason.
func stopHeld(t *testing.T, v stockVisit, reason string) {
	t.Helper()
	r := stopAsked(v.s)
	if r.State != harness.NativeStopping || r.Waiting == "" || !strings.Contains(r.Waiting, reason) || r.Error != "" {
		t.Fatalf("stop: %+v", r)
	}
	select {
	case <-v.s.native.Done():
		t.Fatal("the stop ended the client")
	default:
	}
	t.Logf("the stop waits for %s", r.Waiting)
}

// stockDuringShell are the commands a person can type while a "!" command
// runs: ones that open a dialog over it, and ones that leave its conversation.
var stockDuringShell = map[string][]string{
	"claude":  {"", "/status", "/model", "/config", "/permissions", "/clear"},
	"copilot": {"", "/model", "/new"},
	"codex":   {"", "/status", "/new"},
}

// A "!" command that still runs is unfinished work, whatever the person typed
// after it: the stop waits for it and leaves it alone.
func TestStockClientsAreNotStoppedDuringAShellCommand(t *testing.T) {
	boundQuiesce(t, 8*time.Second)
	for name, commands := range stockDuringShell {
		for _, command := range commands {
			t.Run(name+command, func(t *testing.T) {
				binary, err := exec.LookPath(name)
				if err != nil {
					t.Skipf("stock %s not installed", name)
				}
				c := stockSessionOf(t, name, binary, respond{})
				v := c.visit(t, testutil.PrivateDir(t), "")
				c.turnOver(t, v, stockFirstPrompt)
				for _, part := range []string{"!", pasted("sleep 600"), "\r"} {
					waitQuiet(t, v.s.native)
					v.press(part)
				}
				sleeps := func() bool { return sleeping("600") }
				if !testutil.Eventually(20*time.Second, sleeps) {
					t.Fatal("the shell command did not start")
				}
				if command != "" {
					// Its clock keeps the terminal from going quiet.
					v.submitDrawn(t, command)
				}
				if name == "claude" && command != "" && command != "/clear" && !testutil.Eventually(20*time.Second, func() bool {
					record, _, _ := v.s.claudeStatus()
					return record.Status == claudeStatusWaiting
				}) {
					t.Fatalf("%s opened no dialog over the shell command", command)
				}
				if name == "copilot" && command == "/new" {
					c.turnOver(t, v, stockThirdPrompt)
				}
				stopHeld(t, v, "")
				if !sleeps() {
					t.Fatal("the stop ended the shell command")
				}
			})
		}
	}
}

// submitDrawn submits text once the client has drawn it. Work in progress keeps some
// clients' terminals from going quiet.
func (v stockVisit) submitDrawn(t *testing.T, text string) {
	t.Helper()
	word, _, _ := strings.Cut(text, " ")
	v.press(pasted(text))
	if !testutil.Eventually(20*time.Second, func() bool {
		return strings.Contains(string(v.s.native.Tail(16<<10)), word)
	}) {
		t.Fatalf("%s was not drawn", text)
	}
	v.press("\r")
}

// sleeping reports whether a command "sleep seconds" runs.
func sleeping(seconds string) bool {
	names, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	return slices.ContainsFunc(names, func(name string) bool {
		line, _ := os.ReadFile(name)
		return string(line) == "sleep\x00"+seconds+"\x00"
	})
}

// What a person started in one Copilot session can end after they were answered
// in the next. The stop then keeps the session they prompted last, although the
// other was written last.
func TestStockClientsKeepTheSessionPromptedLast(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	for _, command := range []string{"/new", "/fork"} {
		for _, run := range []copilotRun{byTool, byShell, byAutopilot} {
			t.Run(fmt.Sprintf("copilot%s/%s", command, run), func(t *testing.T) {
				c, v := stockCopilotSleeping(t, testutil.PrivateDir(t), "12", run)
				left := v.s.copilotSession()
				v.submitDrawn(t, command)
				if !testutil.Eventually(20*time.Second, func() bool {
					opened, _ := filepath.Glob(filepath.Join(v.home, "session-state", "*", "inuse.*.lock"))
					return len(opened) == 2
				}) {
					t.Fatalf("%s opened no session", command)
				}
				// Until Copilot says this, a prompt is lost or goes to the
				// session it is leaving. A fork's spinner keeps the terminal
				// from going quiet.
				if !testutil.Eventually(20*time.Second, func() bool {
					return strings.Contains(string(v.s.native.Tail(64<<10)), "MCP Servers reloaded")
				}) {
					t.Fatalf("%s did not finish opening its session", command)
				}
				v.submitDrawn(t, stockThirdPrompt)
				if !testutil.Eventually(60*time.Second, func() bool {
					return v.s.copilotSession() != left && c.ended(v.s) == nil
				}) {
					t.Fatal("the prompt in the new session was not answered")
				}
				ended := func() bool {
					state, err := harness.ReadCopilotState(copilotHome, left, 8<<20)
					idle, _ := harness.CopilotIdle(state, 8<<20)
					return err == nil && idle && !sleeping("12") &&
						(run != byAutopilot || bytes.Contains(state.Events, []byte(`"isAutopilotContinuation":true`)))
				}
				if !testutil.Eventually(40*time.Second, ended) {
					t.Fatal("the command left running did not end")
				}
				r := stopAsked(v.s)
				if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID == left {
					t.Fatalf("stop: %+v, after leaving %s", r, left)
				}
				state, err := c.capture(v.home, r.ThreadID)
				if err != nil {
					t.Fatal(err)
				}
				if turn, err := state.FinalTurn(8 << 20); err != nil || turn != r.TurnID {
					t.Fatalf("captured turn %q, %v; the stop reported %q", turn, err, r.TurnID)
				}
			})
		}
	}
}

// A Copilot that died during a turn or a "!" command records no end of it. Once
// its session is reopened and prompted, the stop doesn't wait for what died.
func TestStockClientsStopAfterACrash(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	for _, run := range []copilotRun{byTool, byShell} {
		t.Run(fmt.Sprintf("copilot/%s", run), func(t *testing.T) {
			home := testutil.PrivateDir(t)
			c, v := stockCopilotSleeping(t, home, "600", run)
			id := v.s.copilotSession()
			if err := syscall.Kill(-v.s.native.PID(), syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			<-v.s.native.Done()
			reopened := c.visit(t, home, id)
			c.turnOver(t, reopened, stockThirdPrompt)
			if r := stopAsked(reopened.s); r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != id {
				t.Fatalf("stop: %+v, want %s", r, id)
			}
		})
	}
}

// copilotRun is how Copilot comes to run a command: with a tool, as a person's
// "!" command, or with a tool in Autopilot, where Copilot then prompts itself.
type copilotRun string

const (
	byTool      copilotRun = "tool"
	byShell     copilotRun = "shell"
	byAutopilot copilotRun = "autopilot"
)

// copilotNextMode, Shift-Tab, goes from Interactive to Plan, to Autopilot and
// back to Interactive.
const copilotNextMode = "\x1b[Z"

// stockCopilotSleeping starts Copilot in home and has it run "sleep seconds"
// after a first turn.
func stockCopilotSleeping(t *testing.T, home, seconds string, run copilotRun) (stockSession, stockVisit) {
	t.Helper()
	client := stockClients(t)["copilot"]
	binary, err := exec.LookPath("copilot")
	if err != nil {
		t.Skip("stock Copilot not installed")
	}
	m := newStockModel(t, respond{tool: &stockTool{"sleep " + seconds}})
	c := stockSession{journals: client.journal, capture: client.capture,
		ended: func(s *server) error {
			state, err := harness.ReadCopilotState(copilotHome, s.copilotSession(), 8<<20)
			if err == nil {
				_, _, err = harness.EndedCopilotTurn(state, 8<<20)
			}
			return err
		},
		visit: func(t *testing.T, home, thread string) stockVisit { return client.visit(t, binary, m, home, thread) }}
	v := c.visit(t, home, "")
	c.turnOver(t, v, stockFirstPrompt)
	if run != byTool {
		waitQuiet(t, v.s.native)
	}
	switch run {
	case byShell:
		v.press("!")
		v.submitDrawn(t, "sleep "+seconds)
	case byAutopilot:
		for _, mode := range []string{"Plan", "Autopilot"} {
			v.press(copilotNextMode)
			if !testutil.Eventually(10*time.Second, func() bool {
				return strings.Contains(harness.NativeExitOutput(v.s.native.Tail(2<<10), 4), mode+" ·")
			}) {
				t.Fatalf("Copilot did not enter %s mode", mode)
			}
		}
		fallthrough
	default:
		v.submitDrawn(t, stockSecondPrompt)
	}
	if !testutil.Eventually(20*time.Second, func() bool {
		// Copilot records it a moment after it starts.
		state, err := harness.ReadCopilotState(copilotHome, v.s.copilotSession(), 8<<20)
		idle, _ := harness.CopilotIdle(state, 8<<20)
		return err == nil && !idle && sleeping(seconds)
	}) {
		t.Fatal("the command did not start")
	}
	return c, v
}
