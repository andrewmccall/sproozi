package main

import (
	"encoding/json"
	"fmt"
	"net/http"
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

// answerCodex streams part of an answer that never ends, or a tool call.
func answerCodex(w http.ResponseWriter, r *http.Request, answer respond) {
	if answer.silent {
		<-r.Context().Done()
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string) {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		w.(http.Flusher).Flush()
	}
	send(`{"type":"response.created","response":{"id":"resp_2","status":"in_progress","output":[]}}`)
	if answer.tool == nil {
		send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_2","type":"message",` +
			`"status":"in_progress","role":"assistant","content":[]}}`)
		send(`{"type":"response.output_text.delta","item_id":"msg_2","output_index":0,"content_index":0,"delta":"PARTIAL"}`)
		<-r.Context().Done()
		return
	}
	arguments, _ := json.Marshal(map[string]any{"cmd": answer.tool.command, "yield_time_ms": 30000})
	item, _ := json.Marshal(map[string]any{"id": "fc_1", "type": "function_call", "status": "completed",
		"call_id": "call_stock", stockName: "exec_command", "arguments": string(arguments)})
	send(`{"type":"response.output_item.done","output_index":0,"item":` + string(item) + `}`)
	send(`{"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[` + string(item) +
		`],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`)
}

// The installed clients, killed at a deadline while idle, in a dialog, or at
// any point of a turn, leave a conversation that is saved and that the client
// resumes. The cut turn is saved as interrupted. A later stop without another prompt keeps it too. A
// client update that records a running turn another way fails here rather than
// losing a person's conversation.
func TestStockClientsAreSavedAtTheirDeadline(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	dialogs := map[string]string{"claude": "/memory", "copilot": "/model", "codex": "/model"}
	started := filepath.Join(testutil.PrivateDir(t), "started")
	for name, dialog := range dialogs {
		binary, err := exec.LookPath(name)
		if err != nil {
			t.Logf("stock %s not installed", name)
			continue
		}
		for during, tc := range map[string]struct {
			second respond
			typed  string
			cut    bool
			shell  string
		}{
			"idle":   {},
			"dialog": {typed: dialog},
			"text":   {second: respond{hold: true}, cut: true},
			"silent": {second: respond{silent: true}, cut: true},
			"tool":   {second: respond{tool: &stockTool{"touch " + started + "; sleep 600"}}, cut: true},
			// Claude Code records a person's "!" command only once it ended.
			"command": {shell: "touch " + started + "; sleep 600", cut: name != "claude"},
		} {
			t.Run(name+"/"+during, func(t *testing.T) {
				_ = os.Remove(started)
				c := stockSessionOf(t, name, binary, tc.second)
				homes := stockHomes(t, 3)
				v := c.visit(t, homes[0], "")
				c.turnOver(t, v, stockFirstPrompt)
				if tc.typed != "" {
					v.enter(t, tc.typed)
				}
				if tc.shell != "" {
					c.startShell(t, v, tc.shell, started)
				} else if tc.cut {
					c.startTurn(t, v, tc.second, started)
				}
				state, thread := saveAtDeadline(t, v, homes[1])
				if cut := state.Interrupted() != ""; cut != tc.cut {
					t.Fatalf("saved turn %q as interrupted", state.Interrupted())
				}
				// Claude Code writes no end of a turn that a person interrupted
				// before any output, so there only the supervisor knows that the
				// turn still ran (TestStockClientsAreNotStoppedDuringATurn).
				if tc.cut && (name != "claude" || tc.second.tool != nil) {
					if turn, err := ordinaryCapture(t, v.s, homes[0], thread); err == nil {
						t.Fatalf("an ordinary stop captured the running turn %q", turn)
					}
				}

				// A visit nobody prompted keeps the cut turn at its stop.
				v = resumeStock(t, c, homes[1], thread)
				waitQuiet(t, v.s.native)
				r := v.s.quiesce()
				if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread {
					t.Fatalf("stop of the resumed visit: %+v", r)
				}
				kept := capture(t, v.s, homes[1], thread, harness.UnendedTurn(state.Interrupted()))
				if kept.Interrupted() != state.Interrupted() {
					t.Fatalf("kept turn %q as interrupted, want %q", kept.Interrupted(), state.Interrupted())
				}
				if err := savedsession.WriteConversation(homes[2], kept); err != nil {
					t.Fatal(err)
				}

				v = resumeStock(t, c, homes[2], thread)
				c.turnOver(t, v, stockResumedPrompt)
				request := c.resumed()
				for text, want := range map[string]bool{stockFirstPrompt: true, "STOCK_ANSWER": true,
					stockSecondPrompt: tc.cut && tc.shell == ""} {
					if strings.Contains(request, text) != want {
						t.Errorf("the resumed model request has %q: %v, want %v", text, !want, want)
					}
				}
				if r = v.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" {
					t.Fatalf("stop after another turn: %+v", r)
				}
				if _, err := ordinaryCapture(t, v.s, homes[2], thread); err != nil {
					t.Fatalf("ordinary capture after another turn: %v", err)
				}
			})
		}
		t.Run(name+"/no turn", func(t *testing.T) {
			c := stockSessionOf(t, name, binary, respond{})
			v := c.visit(t, stockHomes(t, 1)[0], "")
			waitQuiet(t, v.s.native)
			if _, err := v.s.native.Stop(t.Context()); err != nil {
				t.Log(err)
			}
			if thread := openConversation(t, v.s); thread != "" {
				t.Fatalf("reported conversation %q, which has no turn", thread)
			}
		})
	}
}

// startTurn submits the second prompt and waits until its turn runs, with its
// tool if it has one, which creates started.
func (c stockSession) startTurn(t *testing.T, v stockVisit, answer respond, started string) {
	t.Helper()
	v.submit(t, stockSecondPrompt)
	if !testutil.Eventually(60*time.Second, func() bool {
		_, err := os.Stat(started)
		return c.asked() && c.wrote(v, stockSecondPrompt) &&
			(answer.tool == nil || err == nil && c.wrote(v, "_stock"))
	}) {
		t.Fatal("the second turn did not start")
	}
}

// startShell runs command, which creates started, as a person's "!" command.
// The client redraws while it runs, so the terminal is not quiet after it.
func (c stockSession) startShell(t *testing.T, v stockVisit, command, started string) {
	t.Helper()
	for _, part := range []string{"!", pasted(command), "\r"} {
		waitQuiet(t, v.s.native)
		v.press(part)
	}
	if !testutil.Eventually(60*time.Second, func() bool {
		_, err := os.Stat(started)
		return err == nil && (v.s.config.Harness != harness.NativeCopilot || c.wrote(v, started))
	}) {
		t.Fatal("the command did not start")
	}
}

func stockHomes(t *testing.T, n int) []string {
	t.Helper()
	root, homes := testutil.PrivateDir(t), make([]string, n)
	for i := range homes {
		homes[i] = filepath.Join(root, fmt.Sprint(i), "home")
		if err := os.MkdirAll(homes[i], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return homes
}

func openConversation(t *testing.T, s *server) string {
	t.Helper()
	adapter, err := adapterFor(s.config.Harness)
	if err != nil {
		t.Fatal(err)
	}
	thread, known := adapter.open(s)
	if !known {
		t.Error("the open conversation is unknown")
	}
	return thread
}

// saveAtDeadline kills the visit as its deadline does, captures the
// conversation the supervisor reports open and restores it in next.
func saveAtDeadline(t *testing.T, v stockVisit, next string) (harness.ConversationState, string) {
	t.Helper()
	v.s.noteOpen()
	if _, err := v.s.native.Stop(t.Context()); err != nil {
		t.Log(err)
	}
	thread := openConversation(t, v.s)
	state := capture(t, v.s, v.home, thread, harness.AnyTurn)
	if err := savedsession.WriteConversation(next, state); err != nil {
		t.Fatal(err)
	}
	return state, thread
}

func capture(t *testing.T, s *server, home, thread string, unended harness.UnendedTurn) harness.ConversationState {
	t.Helper()
	h, err := harness.Managed(s.config.Harness)
	if err != nil {
		t.Fatal(err)
	}
	state, err := h.CaptureState(home, workspace, thread, unended, 8<<20)
	if err != nil {
		t.Fatalf("capture of %q: %v", thread, err)
	}
	return state
}

func ordinaryCapture(t *testing.T, s *server, home, thread string) (string, error) {
	t.Helper()
	h, err := harness.Managed(s.config.Harness)
	if err != nil {
		t.Fatal(err)
	}
	state, err := h.CaptureState(home, workspace, thread, "", 8<<20)
	if err != nil {
		return "", err
	}
	return state.FinalTurn(8 << 20)
}

// resumeStock resumes thread as activate does, knowing its cut turn before the
// client starts.
func resumeStock(t *testing.T, c stockSession, home, thread string) stockVisit {
	t.Helper()
	adapter := nativeAdapters[c.kind]
	previous := *adapter.home
	*adapter.home = home
	turn := interruptedTurn(adapter, config{Harness: c.kind, RolloutMaxBytes: 8 << 20}, thread)
	*adapter.home = previous
	v := c.visit(t, home, thread)
	v.s.mu.Lock()
	v.s.interrupted = turn
	v.s.mu.Unlock()
	return v
}
