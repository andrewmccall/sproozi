package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
)

// stockHookSocket names, in the environment of a Claude Code this test
// started, the socket its lifecycle hooks report to.
const stockHookSocket = "SPROOZI_TEST_HOOK_SOCKET"

// TestStockClaudeHook is the hook command of the Claude Code that
// TestStockClientsStopAndResumeAfterATurnThatDidNotComplete starts: it
// reports to that test's server as `native-session observe-claude` does.
func TestStockClaudeHook(t *testing.T) {
	path := os.Getenv(stockHookSocket)
	if path == "" {
		t.Skip("not a hook of a stock Claude Code")
	}
	socketPath = path
	if err := control(opClaudeHook); err != nil {
		t.Fatal(err)
	}
}

const (
	// stockMessage names a message in both model APIs.
	stockMessage = "message"
	// stockName names the tool a model calls.
	stockName = "name"
	// stockDescription is what both clients' shell tools require beside the
	// command.
	stockDescription = "description"
)

// stockTool asks the model's caller to run command in its shell.
type stockTool struct{ command string }

// stockModel is a loopback model API for Claude Code (Messages) and Copilot
// (Responses). It answers every prompt except the second, which second
// answers instead, and keeps the resumed prompt's request.
type stockModel struct {
	*httptest.Server
	mu      sync.Mutex
	asked   int
	resumed string
}

// respond is what the model does with the second prompt's request: a refusal,
// a tool call, or part of an answer that never ends.
type respond struct {
	code int
	body string
	tool *stockTool
	hold bool
	// silent sends nothing, not even headers.
	silent bool
}

func newStockModel(t *testing.T, second respond) *stockModel {
	t.Helper()
	m := &stockModel{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		messages := strings.HasSuffix(r.URL.Path, "/messages")
		if r.Method != http.MethodPost || !messages && !strings.HasSuffix(r.URL.Path, "/responses") {
			http.NotFound(w, r)
			return
		}
		var q struct {
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(body, &q)
		// A request without tools is Claude Code's own, such as a title.
		prompt := ""
		if len(q.Tools) != 0 {
			prompt = lastStockPrompt(string(body))
		}
		answer := respond{}
		m.mu.Lock()
		switch prompt {
		case stockSecondPrompt:
			m.asked++
			// Only its first request asks for the tool.
			if answer = second; m.asked > 1 && second.tool != nil {
				answer = respond{}
			}
		case stockResumedPrompt:
			m.resumed = string(body)
		}
		m.mu.Unlock()
		switch {
		case answer.silent:
			<-r.Context().Done()
		case answer.code != 0:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(answer.code)
			_, _ = io.WriteString(w, answer.body)
		case messages:
			streamMessages(w, r, answer)
		default:
			streamResponses(w, r, answer)
		}
	}))
	t.Cleanup(func() { m.CloseClientConnections(); m.Close() })
	return m
}

// lastStockPrompt is the last of this test's prompts in a request.
func lastStockPrompt(body string) (last string) {
	at := -1
	for _, prompt := range []string{stockFirstPrompt, stockSecondPrompt, stockResumedPrompt} {
		if n := strings.LastIndex(body, prompt); n > at {
			last, at = prompt, n
		}
	}
	return last
}

func (m *stockModel) requests() (second int, resumed string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked, m.resumed
}

func streamEvents(w http.ResponseWriter, events ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
	w.(http.Flusher).Flush()
}

func streamMessages(w http.ResponseWriter, r *http.Request, answer respond) {
	block := map[string]any{"type": "text", "text": ""}
	delta := map[string]any{"type": "text_delta", "text": "STOCK_ANSWER"}
	reason := "end_turn"
	if answer.tool != nil {
		input, _ := json.Marshal(map[string]string{"command": answer.tool.command, stockDescription: "fixture"})
		block = map[string]any{"type": "tool_use", "id": "toolu_stock", stockName: "Bash", "input": map[string]any{}}
		delta, reason = map[string]any{"type": "input_json_delta", "partial_json": string(input)}, "tool_use"
	}
	usage := map[string]any{"input_tokens": 10, "output_tokens": 5}
	streamEvents(w, map[string]any{"type": "message_start", stockMessage: map[string]any{
		"id": fmt.Sprintf("msg_%d", time.Now().UnixNano()), "type": stockMessage, "role": "assistant", "model": "fixture",
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}},
		map[string]any{"type": "content_block_start", "index": 0, "content_block": block},
		map[string]any{"type": "content_block_delta", "index": 0, "delta": delta})
	if answer.hold {
		<-r.Context().Done()
		return
	}
	streamEvents(w, map[string]any{"type": "content_block_stop", "index": 0},
		map[string]any{"type": "message_delta", "usage": usage,
			"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}},
		map[string]any{"type": "message_stop"})
}

func streamResponses(w http.ResponseWriter, r *http.Request, answer respond) {
	id := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	reply := func(status string, output ...any) map[string]any {
		return map[string]any{"id": id, "object": "response", "created_at": time.Now().Unix(), "model": "gpt-6.1-sol",
			"status": status, "output": append([]any{}, output...),
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15,
				"input_tokens_details":  map[string]int{"cached_tokens": 0},
				"output_tokens_details": map[string]int{"reasoning_tokens": 0}}}
	}
	part := map[string]any{"type": "output_text", "text": "STOCK_ANSWER", "annotations": []any{}}
	item := map[string]any{"id": "msg_" + id, "type": stockMessage, "status": "completed", "role": "assistant",
		"content": []any{part}}
	if answer.tool != nil {
		arguments, _ := json.Marshal(map[string]any{"command": answer.tool.command,
			stockDescription: "fixture", "initial_wait": 90})
		item = map[string]any{"id": "fc_" + id, "type": "function_call", "status": "completed", "call_id": "call_stock",
			stockName: "bash", "arguments": string(arguments)}
	}
	streamEvents(w, map[string]any{"type": "response.created", "sequence_number": 0, "response": reply("in_progress")},
		map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": item})
	if answer.hold {
		<-r.Context().Done()
		return
	}
	streamEvents(w, map[string]any{"type": "response.output_item.done", "sequence_number": 2,
		"output_index": 0, "item": item},
		map[string]any{"type": "response.completed", "sequence_number": 3, "response": reply("completed", item)})
}

// stockClient is what the two clients differ in.
type stockClient struct {
	kind harness.NativeKind
	// task and model are a task launch's; empty for an interactive one.
	task, model string
	// start returns the launch of one visit in home.
	start func(t *testing.T, c stockClient, m *stockModel, home, thread string) (args, env []string)
	// journal is the glob, under the home, of the conversation's journal.
	journal string
	// completed marks each turn that completed in the journal, and failed
	// one that ended on a refusal.
	completed, failed string
	// interrupted reports, from the client's own records, that the
	// interrupted turn is over.
	interrupted func(home, journal string) bool
	// escapes is how often Esc is pressed: Copilot wants a second one within
	// a moment, Claude Code one.
	escapes time.Duration
	// takesBack: the client removes a prompt interrupted before any output.
	takesBack bool
	set       func(home string)
	capture   func(home, thread string) (harness.ConversationState, error)
}

func stockClaude(t *testing.T) stockClient {
	root := testutil.PrivateDir(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return stockClient{kind: harness.NativeClaude, journal: "projects/*/*.jsonl",
		completed: `"subtype":"turn_duration"`, failed: `"isApiErrorMessage":true`, escapes: 2 * time.Second,
		interrupted: func(home, _ string) bool {
			records, _ := filepath.Glob(filepath.Join(home, "sessions", "*.json"))
			for _, name := range records {
				if data, err := os.ReadFile(name); err == nil && bytes.Contains(data, []byte(`"status":"idle"`)) {
					return true
				}
			}
			return false
		},
		set: func(home string) { claudeHome = home },
		capture: func(home, thread string) (harness.ConversationState, error) {
			return harness.CaptureClaudeState(home, workspace, thread, 8<<20)
		},
		start: func(t *testing.T, client stockClient, m *stockModel, home, thread string) ([]string, []string) {
			dir, err := os.MkdirTemp(root, "visit")
			if err != nil {
				t.Fatal(err)
			}
			plugin, settings := filepath.Join(dir, "plugin"), filepath.Join(dir, "settings.json")
			// What a hook prints would reach the model.
			hook := binary + " -test.run=^TestStockClaudeHook$ >/dev/null"
			env := []string{"CLAUDE_CONFIG_DIR=" + home, "ANTHROPIC_BASE_URL=" + m.URL,
				"ANTHROPIC_API_KEY=sproozi-worker-placeholder", stockHookSocket + "=" + socketPath,
				"CLAUDE_CODE_MAX_RETRIES=4"}
			env = append(env, claudeEnvironment(config{Task: client.task})...)
			if err = installManagedClaudePlugin(plugin); err != nil {
				t.Fatal(err)
			}
			if err = installClaudeJSON(settings, harness.ClaudeManagedSettings(hook)); err != nil {
				t.Fatal(err)
			}
			if err = installClaudeJSON(filepath.Join(home, ".claude.json"), claudePreferences(env)); err != nil {
				t.Fatal(err)
			}
			c := config{Instructions: instructions, ThreadID: thread, Task: client.task, Model: client.model,
				ClientConfig: &harness.NativeClientConfig{MCPGateway: controlServer(t).URL}}
			args := fixedPath(claudeArguments(c, testProfile, false), claudeSettings, settings)
			return fixedPath(args, claudePlugin, plugin), env
		}}
}

func stockCopilot() stockClient {
	return stockClient{kind: harness.NativeCopilot, journal: "session-state/*/events.jsonl",
		completed: `"type":"assistant.turn_end"`, failed: `"type":"session.error"`, escapes: 400 * time.Millisecond,
		interrupted: func(_, journal string) bool {
			return strings.Contains(journal, `"type":"abort"`) || !strings.Contains(journal, stockSecondPrompt)
		},
		takesBack: true,
		set:       func(home string) { copilotHome = home },
		capture: func(home, thread string) (harness.ConversationState, error) {
			return harness.CaptureCopilotState(home, thread, 8<<20)
		},
		start: func(t *testing.T, _ stockClient, m *stockModel, _, thread string) ([]string, []string) {
			// The launch files of the visit before name its control server.
			if err := os.RemoveAll(filepath.Dir(copilotMCP)); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(copilotMCP), 0o700); err != nil {
				t.Fatal(err)
			}
			c := config{Harness: harness.NativeCopilot, Instructions: instructions,
				ClientConfig: &harness.NativeClientConfig{MCPGateway: controlServer(t).URL}}
			args, env, err := prepareCopilotLaunch(c, thread, []string{copilotEntry.KeyEnv + "=fixture"})
			if err != nil {
				t.Fatal(err)
			}
			return args, append(env, "COPILOT_PROVIDER_BASE_URL="+m.URL+"/v1")
		}}
}

// stockVisit is a running client with its supervisor.
type stockVisit struct {
	s     *server
	home  string
	press func(keys string)
}

// visit starts the client in home as the supervisor launches it, resuming
// thread when set, with the supervisor's control socket served.
func (c stockClient) visit(t *testing.T, binary string, m *stockModel, home, thread string) stockVisit {
	t.Helper()
	c.set(home)
	launched := thread
	s := newServer(config{Harness: c.kind, RolloutMaxBytes: 8 << 20, ThreadID: thread, Task: c.task}, false)
	if nativeAdapters[c.kind].namesSession {
		launched = cmp.Or(thread, "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a")
		s.launchID = launched
	}
	socketPath = filepath.Join(testutil.PrivateDir(t), "control.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	args, env := c.start(t, c, m, home, launched)
	native, err := nativepty.Start(nativepty.Launch{Executable: binary, Args: args, Dir: workspace,
		Env: append([]string{"HOME=" + agentHome, "PATH=" + os.Getenv("PATH"), "TERM=xterm-256color", "LANG=C.UTF-8"},
			env...), Size: nativepty.Size{Rows: 45, Columns: 150}})
	if err != nil {
		t.Fatal(err)
	}
	s.native = native
	s.apply(change{event: evActivate})
	return stockVisit{s: s, home: home, press: attachStock(t, s, native)}
}

// attachStock answers what the client asks a terminal, as an attached client
// would, and returns the function that sends it keys.
func attachStock(t *testing.T, s *server, native *nativepty.Supervisor) func(keys string) {
	t.Helper()
	terminal, err := native.Attach(0)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for {
			out, err := terminal.Read(t.Context())
			if err != nil || out.Exited {
				return
			}
			for query, reply := range map[string]string{"\x1b[6n": "\x1b[1;1R", "\x1b[c": "\x1b[?1;2c", "\x1b[?u": "\x1b[?0u"} {
				if bytes.Contains(out.Data, []byte(query)) {
					_, _ = terminal.Write([]byte(reply))
				}
			}
		}
	}()
	t.Cleanup(func() {
		_, _ = native.Stop(t.Context())
		_ = terminal.Close()
		<-answered
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("terminal: %s", harness.NativeExitOutput(native.Tail(16<<10), 20))
		}
	})
	return func(keys string) {
		if _, err := s.writeInput(terminal, []byte(keys)); err != nil {
			t.Error(err)
		}
	}
}

// read is the conversation's journal, empty before there is one.
func (c stockClient) read(home string) string {
	names, _ := filepath.Glob(filepath.Join(home, c.journal))
	if len(names) != 1 {
		return ""
	}
	data, _ := os.ReadFile(names[0])
	return string(data)
}

// submit types prompt once the client is idle.
func (v stockVisit) submit(t *testing.T, prompt string) {
	t.Helper()
	for _, part := range []string{pasted(prompt), "\r"} {
		waitQuiet(t, v.s.native)
		v.press(part)
	}
}

// stockClients are the clients of the image this test runs in. A macOS client
// can reach the login keychain whatever its home, so none runs there.
func stockClients(t *testing.T) map[string]stockClient {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("runs the clients of the agent image, on Linux only")
	}
	if info, err := os.Stat(workspace); err != nil || !info.IsDir() {
		t.Skipf("no session workspace at %s: run in the agent image", workspace)
	}
	previousClaude, previousCopilot, previousSocket := claudeHome, copilotHome, socketPath
	t.Cleanup(func() { claudeHome, copilotHome, socketPath = previousClaude, previousCopilot, previousSocket })
	return map[string]stockClient{"claude": stockClaude(t), "copilot": stockCopilot()}
}

// The installed Claude Code and Copilot end a turn as the stop expects, the
// stop keeps the conversation, and the client resumes it. A client update that
// records the end another way fails here rather than trapping a session.
func TestStockClientsStopAndResumeAfterATurnThatDidNotComplete(t *testing.T) {
	for name, client := range stockClients(t) {
		anthropic := func(kind, message string) string {
			return `{"type":"error","error":{"type":"` + kind + `","message":"` + message + `"}}`
		}
		for end, tc := range map[string]struct {
			second    respond
			interrupt bool
			// early: the interruption comes before any output.
			early bool
		}{
			"provider error": {second: respond{code: 400, body: anthropic("invalid_request_error", "fixture refusal")}},
			"rejected key":   {second: respond{code: 401, body: anthropic("authentication_error", "invalid x-api-key")}},
			// As the gateway refuses it (internal/endpoints/model).
			"spent budget": {second: respond{code: 429, body: `{"type":"error","error":{"type":"budget_error",` +
				`"code":"budget_exhausted","message":"model budget exhausted"}}`}},
			"Esc while text streams": {second: respond{hold: true}, interrupt: true},
			"Esc while a tool runs":  {second: respond{tool: &stockTool{"sleep 600"}}, interrupt: true},
			"Esc before any output":  {second: respond{silent: true}, interrupt: true, early: true},
			"Esc during a retry": {second: respond{code: 500, body: anthropic("api_error", "fixture")},
				interrupt: true, early: true},
			"no interruption, no fail": {},
		} {
			t.Run(name+"/"+end, func(t *testing.T) {
				binary, err := exec.LookPath(name)
				if err != nil {
					t.Skipf("stock %s not installed", name)
				}
				m := newStockModel(t, tc.second)
				root := testutil.PrivateDir(t)
				home, next := filepath.Join(root, "one"), filepath.Join(root, "two")
				for _, dir := range []string{home, next} {
					if err = os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				v := client.visit(t, binary, m, home, "")
				v.submit(t, stockFirstPrompt)
				if !testutil.Eventually(60*time.Second, func() bool {
					return strings.Contains(client.read(home), client.completed)
				}) {
					t.Fatal("the first turn did not complete")
				}
				v.submit(t, stockSecondPrompt)
				client.awaitEnd(t, v, m, tc.second.code != 0, tc.interrupt)

				r := v.s.quiesce()
				if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" || r.ThreadID == "" || r.Turnless {
					t.Fatalf("stop: %+v", r)
				}
				state, err := client.capture(home, r.ThreadID)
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

				resumed := client.visit(t, binary, m, next, r.ThreadID)
				before := strings.Count(client.read(next), client.completed)
				// Copilot answers a prompt that comes while it loads its account's
				// policy with a request to try again, and begins no turn.
				taken := func() bool { return strings.Contains(client.read(next), stockResumedPrompt) }
				for try := 0; try < 3 && !taken(); try++ {
					resumed.submit(t, stockResumedPrompt)
					testutil.Eventually(20*time.Second, taken)
				}
				if !testutil.Eventually(60*time.Second, func() bool {
					return strings.Count(client.read(next), client.completed) > before
				}) {
					t.Fatal("the resumed conversation's turn did not complete")
				}
				_, request := m.requests()
				for _, want := range []string{stockFirstPrompt, "STOCK_ANSWER", stockSecondPrompt} {
					if want == stockSecondPrompt && tc.early && client.takesBack {
						continue
					}
					if !strings.Contains(request, want) {
						t.Errorf("the resumed model request lacks %q", want)
					}
				}
				if r = resumed.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" {
					t.Fatalf("stop of the resumed visit: %+v", r)
				}
			})
		}
	}
}

// awaitEnd waits until the client's own records show that its second turn is
// over, pressing Esc when interrupt is set.
func (c stockClient) awaitEnd(t *testing.T, v stockVisit, m *stockModel, refused, interrupt bool) {
	t.Helper()
	if !testutil.Eventually(60*time.Second, func() bool {
		second, _ := m.requests()
		return second != 0 && strings.Contains(c.read(v.home), stockSecondPrompt)
	}) {
		t.Fatal("the second prompt did not reach the model")
	}
	var pressed time.Time
	if !testutil.Eventually(3*time.Minute, func() bool {
		journal := c.read(v.home)
		switch {
		case !interrupt && refused:
			return strings.Contains(journal, c.failed)
		case !interrupt:
			return strings.Count(journal, c.completed) == 2
		case c.interrupted(v.home, journal):
			return true
		case time.Since(pressed) > c.escapes:
			pressed = time.Now()
			v.press("\x1b")
		}
		return false
	}) {
		t.Fatal("the second turn did not end")
	}
}

// A stop leaves a client alone while its turn runs: while text streams, a
// tool runs, or the client waits to repeat a refused call.
func TestStockClientsAreNotStoppedDuringATurn(t *testing.T) {
	boundQuiesce(t, 8*time.Second)
	for name, client := range stockClients(t) {
		for during, second := range map[string]respond{
			"text":  {hold: true},
			"tool":  {tool: &stockTool{"sleep 600"}},
			"retry": {code: 500, body: `{"type":"error","error":{"type":"api_error","message":"fixture"}}`},
		} {
			t.Run(name+"/"+during, func(t *testing.T) {
				binary, err := exec.LookPath(name)
				if err != nil {
					t.Skipf("stock %s not installed", name)
				}
				m := newStockModel(t, second)
				v := client.visit(t, binary, m, testutil.PrivateDir(t), "")
				v.submit(t, stockFirstPrompt)
				if !testutil.Eventually(60*time.Second, func() bool {
					return strings.Contains(client.read(v.home), client.completed)
				}) {
					t.Fatal("the first turn did not complete")
				}
				v.submit(t, stockSecondPrompt)
				// A third refusal leaves the client waiting seconds to retry.
				requests := 1
				if during == "retry" {
					requests = 3
				}
				if !testutil.Eventually(60*time.Second, func() bool {
					second, _ := m.requests()
					return second >= requests && strings.Contains(client.read(v.home), stockSecondPrompt)
				}) {
					t.Fatal("the second prompt did not reach the model")
				}
				if r := v.s.quiesce(); r.State != harness.NativeStopping || r.Waiting == "" || r.Error != "" {
					t.Fatalf("stop during a turn: %+v", r)
				}
				select {
				case <-v.s.native.Done():
					t.Fatal("the stop ended the client during its turn")
				default:
				}
			})
		}
	}
}

// The installed Claude Code completes a task on each current model. What it
// records differs by model, and by whether its MCP server connected before the
// prompt, so a client update that adds a record fails here rather than leaving
// a finished task running.
func TestStockClaudeCompletesATask(t *testing.T) {
	client := stockClients(t)["claude"]
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("stock Claude Code not installed")
	}
	for _, model := range []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-haiku-5-5", "claude-fable-5-2"} {
		for name, tc := range map[string]struct {
			task   string
			second respond
		}{
			"answer": {task: stockFirstPrompt},
			// The MCP server connects while the tool runs.
			"tool": {task: stockSecondPrompt, second: respond{tool: &stockTool{"sleep 2"}}},
		} {
			t.Run(model+"/"+name, func(t *testing.T) {
				client.task, client.model = tc.task, model
				v := client.visit(t, binary, newStockModel(t, tc.second), testutil.PrivateDir(t), "")
				if !testutil.Eventually(60*time.Second, func() bool {
					_, _, err = v.s.observeClaudeTurn()
					return err == nil
				}) {
					t.Fatalf("the task did not complete: %v; %+v", err, *v.s.claudeCompletion())
				}
			})
		}
	}
}
