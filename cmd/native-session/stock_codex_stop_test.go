package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"golang.org/x/sys/unix"
)

const (
	stockFirstPrompt   = "STOCK_FIRST remember lilac-marten-683."
	stockSecondPrompt  = "STOCK_SECOND remember copper-swift-927."
	stockResumedPrompt = "STOCK_RESUMED use what you remember."
	// stockCompleted ends a turn that completed, and one that failed, which
	// carries an error.
	stockCompleted = "task_complete"
)

// stockProvider is a loopback Responses API. It answers every prompt except
// the second, which fail answers instead, and keeps the resumed prompt's
// request.
type stockProvider struct {
	*httptest.Server
	mu      sync.Mutex
	resumed string
	second  chan struct{}
}

func newStockProvider(t *testing.T, fail func(http.ResponseWriter, *http.Request)) *stockProvider {
	t.Helper()
	p := &stockProvider{second: make(chan struct{}, 64)}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		switch last := lastPrompt(body); last {
		case stockSecondPrompt:
			p.second <- struct{}{}
			fail(w, r)
			return
		case stockResumedPrompt:
			p.mu.Lock()
			p.resumed = string(body)
			p.mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		item := `{"id":"msg_1","type":"message","status":"completed","role":"assistant",` +
			`"content":[{"type":"output_text","text":"STOCK_ANSWER","annotations":[]}]}`
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + item +
				`],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	t.Cleanup(func() { p.CloseClientConnections(); p.Close() })
	return p
}

// lastPrompt is the text of a request's last user message.
func lastPrompt(body []byte) string {
	var q struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	_ = json.Unmarshal(body, &q)
	var last string
	for _, item := range q.Input {
		if item.Role == "user" && len(item.Content) != 0 {
			last = item.Content[0].Text
		}
	}
	return last
}

// stockCodexVisit starts the installed Codex as the supervisor launches it,
// in its own home, resuming thread when set and submitting prompt when set.
// The returned function sends keys to its terminal.
func stockCodexVisit(t *testing.T, binary string, p *stockProvider, home, repository, thread,
	prompt string) (*server, func(keys string)) {
	t.Helper()
	c := config{Harness: harness.NativeCodex, Instructions: instructions, InstructionDigest: digest(),
		Model: "gpt-6.1-sol", RolloutMaxBytes: 8 << 20, ThreadID: thread,
		ClientConfig: &harness.NativeClientConfig{MCPGateway: controlServer(t).URL},
		Options: []string{`model_provider="fixture"`, `model_providers.fixture.name="fixture"`,
			`model_providers.fixture.base_url="` + p.URL + `/v1"`, `model_providers.fixture.wire_api="responses"`,
			`model_providers.fixture.env_key="FIXTURE_KEY"`, `model_providers.fixture.request_max_retries=0`,
			`model_providers.fixture.stream_max_retries=0`, `model_providers.fixture.supports_websockets=false`,
			`projects."` + repository + `".trust_level="trusted"`}}
	args := fixedPath(codexArguments(c, thread), workspace, repository)
	if prompt != "" {
		args = append(args, "--", prompt)
	}
	native, err := nativepty.Start(nativepty.Launch{Executable: binary, Args: args, Dir: repository,
		Env: []string{"CODEX_HOME=" + home, "HOME=" + filepath.Dir(home), "FIXTURE_KEY=fixture", "PATH=" + os.Getenv("PATH"),
			"TERM=xterm-256color", "LANG=en_US.UTF-8"}, Size: nativepty.Size{Rows: 40, Columns: 140}})
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(c, false)
	s.native = native
	s.apply(change{event: evActivate})
	terminal, err := native.Attach(0)
	if err != nil {
		t.Fatal(err)
	}
	// Answer what Codex asks a terminal, as the attached client would.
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
	return s, func(keys string) {
		if _, err := s.writeInput(terminal, []byte(keys)); err != nil {
			t.Error(err)
		}
	}
}

// pasted is text as a terminal pastes it, between marks that show where it
// ends. Codex takes keys it reads together for a paste, and an Enter among them
// for a line break. A starved Codex reads text typed long before Enter together
// with it, and nothing it draws, or doesn't, shows that beforehand.
func pasted(text string) string { return "\x1b[200~" + text + "\x1b[201~" }

// waitQuiet waits until the terminal has drawn something and then nothing new
// for half a second. A client that gets no processor time is quiet too, so it
// may not have read the last keys.
func waitQuiet(t *testing.T, native *nativepty.Supervisor) {
	t.Helper()
	var last []byte
	changed := time.Now()
	if !testutil.Eventually(60*time.Second, func() bool {
		if tail := native.Tail(16 << 10); !bytes.Equal(tail, last) {
			last, changed = bytes.Clone(tail), time.Now()
		}
		return len(last) != 0 && time.Since(changed) >= 500*time.Millisecond
	}) {
		t.Fatal("the terminal never went quiet")
	}
}

// turnEnds are the rows that ended a turn in the journal of home, in order.
func turnEnds(home string) (ends []string) {
	state, _, err := readCodexJournal(home, "", 64<<20, time.Time{})
	if err != nil {
		return nil
	}
	for line := range bytes.SplitSeq(state.Rollout, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				Type  string          `json:"type"`
				Error json.RawMessage `json:"error"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil || row.Type != "event_msg" {
			continue
		}
		switch {
		case row.Payload.Type == "turn_aborted":
			ends = append(ends, "aborted")
		case row.Payload.Type == stockCompleted && len(row.Payload.Error) != 0:
			ends = append(ends, "failed")
		case row.Payload.Type == stockCompleted:
			ends = append(ends, "completed")
		}
	}
	return ends
}

// The installed Codex ends a turn as the stop expects, the stop keeps the
// conversation, and Codex resumes it. A client update that writes its journal
// another way fails here rather than trapping a session.
func TestStockCodexStopsAndResumesAfterATurnThatDidNotComplete(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	refuse := func(code int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	hold := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_2\",\"output\":[]}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	for name, tc := range map[string]struct {
		fail  func(http.ResponseWriter, *http.Request)
		first string
		shell string
		// interrupt presses Esc once the second prompt reached the provider.
		interrupt bool
		ends      string
		keeps     []string
	}{
		"rate limit": {fail: refuse(429, `{"error":{"message":"slow down","type":"rate_limit"}}`), first: stockFirstPrompt,
			ends: "completed failed", keeps: []string{stockFirstPrompt, stockSecondPrompt, "STOCK_ANSWER"}},
		// As the gateway refuses it (internal/endpoints/model).
		"spent budget": {fail: refuse(429, `{"error":{"message":"model budget exhausted",`+
			`"type":"budget_error","code":"budget_exhausted"}}`), first: stockFirstPrompt,
			ends: "completed failed", keeps: []string{stockFirstPrompt, stockSecondPrompt, "STOCK_ANSWER"}},
		"rejected key on the first turn": {fail: refuse(401, `{"error":{"message":"Incorrect API key provided"}}`),
			first: stockSecondPrompt, ends: "failed", keeps: []string{stockSecondPrompt}},
		"Esc": {fail: hold, first: stockFirstPrompt, ends: "completed aborted",
			interrupt: true, keeps: []string{stockFirstPrompt, stockSecondPrompt, "STOCK_ANSWER"}},
		"shell command only": {fail: hold, shell: "echo STOCK_SHELL", ends: "completed", keeps: []string{"STOCK_SHELL"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newStockProvider(t, tc.fail)
			root := testutil.PrivateDir(t)
			home, repository := filepath.Join(root, "one", "codex"), filepath.Join(root, "workspace")
			next := filepath.Join(root, "two", "codex")
			for _, dir := range []string{home, next, repository} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			previous := codexHome
			t.Cleanup(func() { codexHome = previous })
			codexHome = home

			s, press := stockCodexVisit(t, binary, p, home, repository, "", tc.first)
			// Each part follows once the terminal is quiet. Text is pasted, so
			// that Enter is a key of its own however late Codex reads it.
			typeKeys := func(parts ...string) {
				for _, part := range parts {
					waitQuiet(t, s.native)
					press(part)
				}
			}
			if tc.first == stockFirstPrompt {
				if !testutil.Eventually(60*time.Second, func() bool { return len(turnEnds(home)) == 1 }) {
					t.Fatal("the first turn did not complete")
				}
				typeKeys(pasted(stockSecondPrompt), "\r")
			}
			if tc.shell != "" {
				typeKeys("!", pasted(tc.shell), "\r")
			}
			if tc.interrupt {
				<-p.second
			}
			var pressed time.Time
			if !testutil.Eventually(60*time.Second, func() bool {
				if strings.Join(turnEnds(home), " ") == tc.ends {
					return true
				}
				// Codex takes Esc only once it shows the turn as running. In its
				// first moments it draws what is typed but ignores Enter, and
				// shows nothing once it takes one. Enter with nothing typed does
				// nothing.
				if key := map[bool]string{tc.interrupt: "\x1b", tc.shell != "": "\r"}[true]; key != "" &&
					time.Since(pressed) > 2*time.Second {
					pressed = time.Now()
					press(key)
				}
				return false
			}) {
				t.Fatalf("turns ended as %q, want %q", turnEnds(home), tc.ends)
			}
			r := s.quiesce()
			if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" || r.ThreadID == "" ||
				r.Exit == nil || r.Exit.Reason != string(nativepty.NativeExit) {
				t.Fatalf("stop: %+v, exit %+v", r, r.Exit)
			}

			state, err := harness.CaptureCodexState(home, r.ThreadID, 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			if err = harness.ValidateCodexContinuity(state, 8<<20); err != nil {
				t.Fatal(err)
			}
			if err = savedsession.WriteConversation(next, state); err != nil {
				t.Fatal(err)
			}
			codexHome = next
			resumed, _ := stockCodexVisit(t, binary, p, next, repository, r.ThreadID, stockResumedPrompt)
			if !testutil.Eventually(60*time.Second, func() bool {
				return strings.Join(turnEnds(next), " ") == tc.ends+" completed"
			}) {
				t.Fatalf("the resumed conversation's turns ended as %q", turnEnds(next))
			}
			p.mu.Lock()
			request := p.resumed
			p.mu.Unlock()
			for _, want := range append(tc.keeps, instructions) {
				if !strings.Contains(request, want) {
					t.Errorf("the resumed model request lacks %q", want)
				}
			}
			if r = resumed.quiesce(); r.State != harness.NativeStopped || r.Error != "" {
				t.Fatalf("stop of the resumed visit: %+v", r)
			}
		})
	}
}

// The stop quits Codex whatever the person left on its screen, and however late
// Codex reads the keys. None of them submits a draft, which would run a command
// or a prompt the person never sent.
func TestStockCodexQuitsWhateverIsOnItsScreen(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	for name, tc := range map[string]struct {
		left    []string
		stalled bool
	}{
		"nothing, stalled":    {stalled: true},
		"shell draft":         {left: []string{"!", pasted("echo STOCK_SHELL")}},
		"shell draft stalled": {left: []string{"!", pasted("echo STOCK_SHELL")}, stalled: true},
		"draft of many lines": {left: []string{pasted("one\ntwo\nthree")}},
		"menu":                {left: []string{"/model", "\r"}},
		"transcript":          {left: []string{"\x14"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newStockProvider(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "{}", http.StatusBadRequest) })
			root := testutil.PrivateDir(t)
			home, repository := filepath.Join(root, "codex"), filepath.Join(root, "workspace")
			for _, dir := range []string{home, repository} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			previous := codexHome
			t.Cleanup(func() { codexHome = previous })
			codexHome = home
			s, press := stockCodexVisit(t, binary, p, home, repository, "", stockFirstPrompt)
			if !testutil.Eventually(60*time.Second, func() bool { return len(turnEnds(home)) == 1 }) {
				t.Fatal("the first turn did not complete")
			}
			for _, part := range tc.left {
				waitQuiet(t, s.native)
				press(part)
			}
			waitQuiet(t, s.native)
			boundQuiesce(t, 15*time.Second)
			if tc.stalled {
				if err := unix.Kill(-s.native.PID(), unix.SIGSTOP); err != nil {
					t.Fatal(err)
				}
				time.AfterFunc(time.Second, func() { _ = unix.Kill(-s.native.PID(), unix.SIGCONT) })
			}
			r := stopAsked(s)
			if r.State != harness.NativeStopped || r.Error != "" || r.Exit == nil ||
				r.Exit.Reason != string(nativepty.NativeExit) || r.Exit.Code != 0 {
				t.Fatalf("stop: %+v, exit %+v", r, r.Exit)
			}
			if ends := turnEnds(home); len(ends) != 1 {
				t.Fatalf("the stop's keys started a turn: %q", ends)
			}
		})
	}
}
