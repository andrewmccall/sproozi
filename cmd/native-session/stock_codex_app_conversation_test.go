package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
)

const appInstructions = "FIXTURE_APP_INSTRUCTIONS"

// begin has the phone start a conversation of its own, as the app does with
// instructions of its own, and returns it.
func (v *codexVendor) begin(t *testing.T, text string) string {
	t.Helper()
	v.mu.Lock()
	p := v.phone
	v.mu.Unlock()
	started, err := p.call("thread/start", map[string]any{"cwd": workspace, "developerInstructions": appInstructions})
	var made struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err != nil || json.Unmarshal(started, &made) != nil || made.Thread.ID == "" {
		t.Fatalf("the phone started %.200s %v", started, err)
	}
	if _, err = p.call("turn/start", map[string]any{codexThreadID: made.Thread.ID,
		"input": []any{map[string]any{"type": "text", "text": text}}}); err != nil {
		t.Fatal(err)
	}
	if !testutil.Eventually(20*time.Second, func() bool { return v.asked(text) }) {
		t.Fatalf("the phone's %s reached no model", text)
	}
	return made.Thread.ID
}

func (v *codexVendor) request(prompt string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.sent[prompt]
}

// A conversation that the app starts holds the app's instructions where the
// terminal's holds Sproozi's. Every end of the visit keeps it, and the next
// visit continues it.
func TestStockCodexKeepsAConversationTheAppStarted(t *testing.T) {
	for _, end := range []string{"stop", "quit", "crash", "deadline", "deadline in its turn"} {
		t.Run(end, func(t *testing.T) {
			v, store := newCodexVendor(), testutil.PrivateDir(t)
			write(t, filepath.Join(store, "auth.json"), codexSignInFile())
			v.on.Store(true)
			visit := codexRemoteVisit(t, v, store, nil, true)
			expectPairing(t, switchOn(t, visit.s))
			visit.submit(t, "TERMINAL_ONE")
			visit.awaitTurns(t, "completed")
			v.prompt(t, "PHONE_TWO")
			visit.awaitTurns(t, "completed completed")
			text := "APP_THREE"
			if end == "deadline in its turn" {
				text = "SLOW_APP_THREE"
			}
			thread := v.begin(t, text)
			if !strings.HasPrefix(text, "SLOW") {
				// turnEnds reads the newest conversation.
				visit.awaitTurns(t, "completed")
			}
			if sent := v.request(text); !strings.Contains(sent, appInstructions) || !strings.Contains(sent, instructions) {
				t.Fatal("the app's and the approved instructions didn't both reach the model")
			}

			unended := harness.UnendedTurn("")
			var reports bytes.Buffer
			visit.s.reports = &reports
			switch end {
			case "stop":
				boundQuiesce(t, 20*time.Second)
				if r := stopAsked(visit.s); r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread {
					t.Fatalf("stop: %+v", r)
				}
			case "quit":
				visit.submit(t, "/quit")
			case "crash":
				_ = syscall.Kill(visit.s.native.PID(), syscall.SIGKILL)
			default:
				unended = harness.AnyTurn
				visit.s.expire()
			}
			if end != "stop" { // A stopped visit ends once its reply is out.
				select {
				case <-visit.s.done:
				case <-time.After(60 * time.Second):
					t.Fatal("the visit did not end")
				}
			}
			if r, ok := harness.ParseNativeExitReport(reports.Bytes()); end != "stop" && (!ok || r.Thread != thread) {
				t.Fatalf("reported %+v, want the conversation %q", r, thread)
			}
			state := capture(t, visit.s, visit.home, thread, unended).(harness.CodexState)
			if err := state.ValidateContinuity(8 << 20); err != nil {
				t.Errorf("the conversation can't be saved: %v", err)
			}

			// Without remote control the launch still supplies the instructions.
			remote := end != "quit"
			next := codexRemoteVisit(t, v, store, &state, remote)
			if remote {
				expectPairing(t, switchOn(t, next.s))
			}
			next.submit(t, "TERMINAL_FOUR")
			if !testutil.Eventually(30*time.Second, func() bool { return v.asked("TERMINAL_FOUR") }) {
				t.Fatal("the resumed conversation reached no model")
			}
			kept, err := harness.CodexRollouts(next.home)
			t.Logf("the next visit has %d conversation(s), %v", len(kept), err)
			sent := v.request("TERMINAL_FOUR")
			if !strings.Contains(sent, text) || !strings.Contains(sent, appInstructions) {
				t.Error("the resumed conversation lacks what went before")
			}
			if !strings.Contains(sent, instructions) {
				t.Error("the approved instructions didn't reach the resumed conversation")
			}
			if strings.Contains(sent, "no longer apply") {
				t.Error("Codex told the model that the approved instructions no longer apply")
			}
		})
	}
}

// bridgePort is the visit's own address of Sproozi's connection.
var bridgePort = regexp.MustCompile(`127\.0\.0\.1:\d+`)

// The file has Codex supply the instructions and changes nothing else: the same
// conversation, resumed with and without it, has the same settings, tools and
// connections.
func TestStockCodexRequirementsChangeNothingElse(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	path := codexRequirements
	_, state := conversationsWithoutTheFile(t, v, store)
	unread := codexRequirements
	seen := map[bool]string{}
	for _, supplied := range []bool{true, false} {
		codexRequirements = path
		if !supplied {
			_ = os.Remove(path)
			codexRequirements = unread
		}
		prompt := fmt.Sprintf("SUPPLIED_%v", supplied)
		visit := codexRemoteVisit(t, v, store, &state, false)
		visit.submit(t, prompt)
		if !testutil.Eventually(30*time.Second, func() bool { return v.asked(prompt) }) {
			t.Fatal("the prompt reached no model")
		}
		visit.awaitTurns(t, "completed completed")
		if got := strings.Contains(v.request(prompt), instructions); got != supplied {
			t.Fatalf("the approved instructions reached the model: %v, want %v", got, supplied)
		}
		args := codexArguments(visit.s.config, state.ThreadID)
		env := append(slices.Clone(visit.s.config.Env), "CODEX_HOME="+codexHome)
		seen[supplied] = codexSettingsSeen(t, visit, v.request(prompt))
		for _, command := range []string{"mcp list --json", "features list"} {
			cmd := exec.Command(codexExecutable, append(strings.Fields(command), codexSettings(args)...)...)
			cmd.Env, cmd.Dir = env, workspace
			out, err := cmd.Output()
			if err != nil || len(out) == 0 {
				t.Fatalf("codex %v: %q %v", command, out, err)
			}
			seen[supplied] += bridgePort.ReplaceAllString(string(out), "bridge")
		}
		visit.s.stop(evTerminate)
		select {
		case <-visit.s.done:
		case <-time.After(60 * time.Second):
			t.Fatal("the visit did not end")
		}
	}
	if seen[true] != seen[false] {
		t.Fatalf("with the file:\n%s\nwithout it:\n%s", seen[true], seen[false])
	}
}

// conversationsWithoutTheFile has the terminal and then the app start a
// conversation in a visit in which Codex doesn't find the file. Until the test
// ends, codexRequirements is where the image's link doesn't lead.
func conversationsWithoutTheFile(t *testing.T, v *codexVendor, store string) (terminal, app harness.CodexState) {
	t.Helper()
	path := codexRequirements
	t.Cleanup(func() { codexRequirements = path })
	codexRequirements = filepath.Join(testutil.PrivateDir(t), "unread.toml")
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	v.on.Store(true)
	visit := codexRemoteVisit(t, v, store, nil, true)
	expectPairing(t, switchOn(t, visit.s))
	visit.submit(t, "TERMINAL_ONE")
	visit.awaitTurns(t, "completed")
	first, _, err := readCodexJournal(visit.home, "", 8<<20, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	second := v.begin(t, "APP_TWO")
	visit.awaitTurns(t, "completed")
	boundQuiesce(t, 20*time.Second)
	if r := stopAsked(visit.s); r.State != harness.NativeStopped {
		t.Fatalf("stop: %+v", r)
	}
	return capture(t, visit.s, visit.home, first.ThreadID, "").(harness.CodexState),
		capture(t, visit.s, visit.home, second, "").(harness.CodexState)
}

// The approved instructions also reach an earlier conversation that the person
// opens in a resumed visit without remote control.
func TestStockCodexSuppliesAnOlderConversation(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	path := codexRequirements
	terminal, app := conversationsWithoutTheFile(t, v, store)
	codexRequirements = path
	s := codexRemoteServer(t, v, store, &terminal, false)
	if err := savedsession.WriteConversation(codexHome, app); err != nil {
		t.Fatal(err)
	}
	if r := s.activate(); r.Error != "" {
		t.Fatalf("activate: %+v", r)
	}
	visit := stockVisit{s: s, home: codexHome, press: attachStock(t, s, s.native)}
	visit.submit(t, "/resume "+app.ThreadID)
	waitQuiet(t, s.native)
	visit.submit(t, "TERMINAL_THREE")
	if !testutil.Eventually(30*time.Second, func() bool { return v.asked("TERMINAL_THREE") }) {
		t.Fatal("the opened conversation reached no model")
	}
	sent := v.request("TERMINAL_THREE")
	if !strings.Contains(sent, "APP_TWO") || strings.Contains(sent, "TERMINAL_ONE") {
		t.Fatal("the prompt went to another conversation")
	}
	if strings.Contains(v.request("APP_TWO"), instructions) || !strings.Contains(sent, instructions) {
		t.Fatal("the approved instructions didn't reach the opened conversation alone")
	}
}

// A conversation keeps the instructions it began with. When the installation's
// have changed since, the next visit supplies the current ones.
func TestStockCodexSuppliesChangedInstructions(t *testing.T) {
	const changed = "FIXTURE_CHANGED_INSTRUCTIONS"
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	v.on.Store(true)
	first := codexRemoteVisit(t, v, store, nil, false)
	first.submit(t, "TERMINAL_ONE")
	first.awaitTurns(t, "completed")
	boundQuiesce(t, 20*time.Second)
	stopped := stopAsked(first.s)
	if stopped.State != harness.NativeStopped {
		t.Fatalf("stop: %+v", stopped)
	}
	state := capture(t, first.s, first.home, stopped.ThreadID, "").(harness.CodexState)

	s := codexRemoteServer(t, v, store, &state, false)
	s.config.Instructions, s.config.InstructionDigest = changed, fmt.Sprintf("%x", sha256.Sum256([]byte(changed)))
	if r := s.activate(); r.Error != "" {
		t.Fatalf("activate: %+v", r)
	}
	next := stockVisit{s: s, home: codexHome, press: attachStock(t, s, s.native)}
	next.submit(t, "TERMINAL_TWO")
	if !testutil.Eventually(30*time.Second, func() bool { return v.asked("TERMINAL_TWO") }) {
		t.Fatal("the resumed conversation reached no model")
	}
	if strings.Contains(v.request("TERMINAL_ONE"), changed) || !strings.Contains(v.request("TERMINAL_TWO"), changed) {
		t.Fatal("the changed instructions didn't reach the resumed conversation alone")
	}
}

// codexSettingsSeen is what the last turn ran under, from its turn context, and
// its request without the conversation and its identifiers.
func codexSettingsSeen(t *testing.T, visit stockVisit, request string) string {
	t.Helper()
	state, _, err := readCodexJournal(visit.home, "", 8<<20, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	for line := range bytes.SplitSeq(state.Rollout, []byte{'\n'}) {
		var row struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal(line, &row) == nil && row.Type == "turn_context" {
			settings = row.Payload
		}
	}
	if settings["approval_policy"] != "never" || settings["sandbox_policy"] == nil {
		t.Fatalf("the turn ran under %v", settings)
	}
	delete(settings, "turn_id")
	delete(settings, "root_turn_id")
	var sent map[string]any
	if err = json.Unmarshal([]byte(request), &sent); err != nil {
		t.Fatal(err)
	}
	// Without the conversation, the input is what Codex declares, such as tools.
	var declared []any
	input, _ := sent["input"].([]any)
	for _, item := range input {
		if row, _ := item.(map[string]any); row["type"] != stockMessage {
			declared = append(declared, item)
		}
	}
	for _, own := range []string{"input", "client_metadata", "prompt_cache_key"} {
		delete(sent, own)
	}
	t.Logf("compared the turn's %v, the request's %v and %d declared items",
		slices.Sorted(maps.Keys(settings)), slices.Sorted(maps.Keys(sent)), len(declared))
	if len(declared) == 0 && sent["tools"] == nil || sent["model"] == nil {
		t.Fatal("the request declares no tools or no model")
	}
	data, err := json.Marshal([]any{settings, sent, declared})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
