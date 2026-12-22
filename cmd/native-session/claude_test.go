package main

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

func TestClaudeLifecycleWaitsForForegroundToolsAndFreshInput(t *testing.T) {
	c := claudeLifecycle{}
	inactive := false
	if c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 0) == nil {
		t.Fatal("Stop without a submitted turn accepted")
	}
	if err := c.accept(claudeHook{Event: claudePromptSubmit}, 1); err != nil {
		t.Fatal(err)
	}
	tool := claudeHook{Event: claudePreTool, ToolID: "toolu_literal", ToolName: claudeBash}
	if err := c.accept(tool, 1); err != nil {
		t.Fatal(err)
	}
	if c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1) == nil {
		t.Fatal("Stop with a foreground tool accepted")
	}
	tool.Event = claudePostTool
	if err := c.accept(tool, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1); err != nil {
		t.Fatal(err)
	}
	s := server{claude: c, inputGeneration: 2}
	if _, _, err := s.observeClaudeTurn(); err == nil {
		t.Fatal("prior Stop reused after fresh accepted input")
	}
	if err := c.accept(claudeHook{Event: claudePromptSubmit}, 2); err != nil {
		t.Fatal(err)
	}
	if c.turn != turnRunning {
		t.Fatal("submitted turn retained earlier completion")
	}
	if c.accept(claudeHook{Event: claudePreTool, ToolID: "task", ToolName: "Task"}, 2) == nil {
		t.Fatal("unsupported delegation accepted")
	}
}

// A failed turn has ended: tools and Stop belong to a running turn, so a
// failure followed by a stray tool and Stop cannot leave a turn both failed
// and completed. Only a new prompt starts another turn.
func TestClaudeFailedTurnAcceptsNoToolOrStopUntilANewPrompt(t *testing.T) {
	inactive := false
	c := claudeLifecycle{}
	if err := c.accept(claudeHook{Event: claudePromptSubmit}, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.accept(claudeHook{Event: claudeStopFailure}, 1); err != nil {
		t.Fatal(err)
	}
	if c.accept(claudeHook{Event: claudePreTool, ToolID: "toolu_after", ToolName: claudeBash}, 1) == nil {
		t.Fatal("tool start accepted after the turn failed")
	}
	if c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1) == nil {
		t.Fatal("Stop accepted after the turn failed")
	}
	if c.turn != turnFailed || len(c.pending) != 0 || c.everCompleted {
		t.Fatalf("failed turn changed by rejected events: %+v", c)
	}
	s := &server{claude: c}
	if s.claudeTurnReady() || !s.claudeTurnless() {
		t.Fatal("a failed only turn is ready or not turnless")
	}
	if d := (&server{claude: c}).claudeCompletion(); d.Completed || !d.Started {
		t.Fatalf("failed turn diagnostics: %+v", d)
	}
	// A new prompt starts a turn that can complete.
	if err := c.accept(claudeHook{Event: claudePromptSubmit}, 2); err != nil {
		t.Fatal(err)
	}
	if err := c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 2); err != nil {
		t.Fatal(err)
	}
	if c.turn != turnCompleted {
		t.Fatalf("turn after a new prompt and Stop: %v", c.turn)
	}
}

func TestClaudeHookBoundToExactNativeSelection(t *testing.T) {
	s := server{config: config{Harness: harness.NativeClaude, ThreadID: selected}, life: lifecycle{phase: phaseActive}}
	path, _ := harness.ClaudeProjectPath(workspace, selected)
	h := &claudeHook{SessionID: selected, TranscriptPath: claudeHome + "/" + path,
		Event: claudePromptSubmit}
	if got := s.claudeHook(h); got.Error != "" {
		t.Fatal(got.Error)
	}
	h.TranscriptPath = "/other/" + path
	if got := s.claudeHook(h); got.Error == "" {
		t.Fatal("foreign hook path accepted")
	}
	h.TranscriptPath = claudeHome + "/" + path
	h.SessionID = "00000000-0000-0000-0000-000000000000"
	if got := s.claudeHook(h); got.Error == "" || s.claude.id != selected {
		t.Fatal("hook whose transcript is another conversation's accepted")
	}
	// /clear and /resume move the person to another conversation, whose hooks
	// say nothing of the turn or tool before.
	s.claude.pending["toolu_before"] = claudeBash
	moved, _ := harness.ClaudeProjectPath(workspace, h.SessionID)
	h.TranscriptPath = claudeHome + "/" + moved
	if got := s.claudeHook(h); got.Error != "" || s.claude.id != h.SessionID || len(s.claude.pending) != 0 ||
		s.claude.turn != turnRunning || s.claude.queued {
		t.Fatalf("hook of the conversation the person moved to: %+v, %+v", got, s.claude)
	}
	s.life.phase = phasePrepared
	if got := s.claudeHook(h); got.Error == "" {
		t.Fatal("inert worker could emit a completion hint")
	}
}

func TestClaudeHookBoundedPinnedPayload(t *testing.T) {
	raw := `{"session_id":"` + selected + `","transcript_path":"/selected","cwd":"/workspace",` +
		`"hook_event_name":"Stop","stop_hook_active":false,"permission_mode":"bypassPermissions"}`
	h, err := readClaudeHook(strings.NewReader(raw))
	if err != nil || h.Event != claudeStop || h.StopActive == nil || *h.StopActive {
		t.Fatalf("pinned payload: %v", err)
	}
	if _, err = readClaudeHook(strings.NewReader(raw + "{}")); err == nil {
		t.Fatal("trailing hook JSON accepted")
	}
	if _, err = readClaudeHook(strings.NewReader(strings.Repeat(" ", claudeHookMaxBytes+1))); err == nil {
		t.Fatal("unbounded hook input accepted")
	}
	// A task's prompt and an MCP tool's output can each exceed 64 KiB.
	task := strings.Repeat("😀", 32<<10)
	prompt, _ := json.Marshal(map[string]any{"session_id": selected, "hook_event_name": claudePromptSubmit,
		"prompt": task})
	if h, err = readClaudeHook(strings.NewReader(string(prompt))); err != nil || h.Prompt != task {
		t.Fatalf("largest task prompt: %v", err)
	}
	output, _ := json.Marshal(map[string]any{"session_id": selected, "hook_event_name": claudePostTool,
		"tool_name": fixtureMCPTool, "tool_use_id": fixtureToolID,
		"tool_response": []map[string]string{{"type": "text", "text": strings.Repeat("x", 512<<10)}}})
	if h, err = readClaudeHook(strings.NewReader(string(output))); err != nil || h.ToolName != fixtureMCPTool {
		t.Fatalf("large MCP output: %v", err)
	}
}

// A hook reports as soon as its payload is complete. Claude Code ends a
// hook's input after writing it, but the hook must not depend on that: one
// that waits for the end of its input instead reports only when the input
// closes, as late as Claude Code's hook timeout, or never once that timeout
// kills it.
func TestClaudeHookReportsACompletePayloadWithoutEndOfInput(t *testing.T) {
	raw := `{"session_id":"` + selected + `","hook_event_name":"Stop","stop_hook_active":false}` + "\n"
	// Whole, and in two writes.
	for _, parts := range [][]string{{raw}, {raw[:20], raw[20:]}} {
		h, err := readClaudeHook(&openInput{t: t, parts: parts})
		if err != nil {
			t.Fatal(err)
		}
		if h.Event != claudeStop {
			t.Fatalf("wrong event %q", h.Event)
		}
	}
}

// openInput is a hook's input that Claude Code has not closed: it serves
// parts, one per read, and then has no end. A read past the last part would
// wait for Claude Code to close the input, so it fails the test instead.
type openInput struct {
	t     *testing.T
	parts []string
}

func (o *openInput) Read(p []byte) (int, error) {
	if len(o.parts) == 0 {
		o.t.Error("hook read past its payload: it would wait for the end of its input")
		return 0, io.EOF
	}
	n := copy(p, o.parts[0])
	if o.parts[0] = o.parts[0][n:]; o.parts[0] == "" {
		o.parts = o.parts[1:]
	}
	return n, nil
}

// sizedHook is a Stop payload of exactly size bytes.
func sizedHook(size int) string {
	head, tail := `{"hook_event_name":"Stop","pad":"`, `"}`
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// The bound counts the object and any whitespace read with it, as the
// reader that read to the end of input did; an incomplete payload and an
// oversized one are told apart.
func TestClaudeHookBoundIsExact(t *testing.T) {
	if _, err := readClaudeHook(strings.NewReader(sizedHook(claudeHookMaxBytes))); err != nil {
		t.Fatalf("payload of exactly the limit: %v", err)
	}
	for name, payload := range map[string]string{
		"object one byte over":   sizedHook(claudeHookMaxBytes + 1),
		"newline past the limit": sizedHook(claudeHookMaxBytes) + "\n",
	} {
		_, err := readClaudeHook(strings.NewReader(payload))
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := readClaudeHook(strings.NewReader(`{"hook_event_name":"Stop"`)); err == nil ||
		!strings.Contains(err.Error(), "incomplete") {
		t.Errorf("incomplete payload: %v", err)
	}
	// One byte over, with input that never ends: refused without reading past
	// the byte that crosses the limit.
	_, err := readClaudeHook(&openInput{t: t, parts: []string{sizedHook(claudeHookMaxBytes + 1)}})
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("oversized open payload: %v", err)
	}
}

func TestExplicitHarnessContractAndClaudeOptionBoundary(t *testing.T) {
	c := config{Harness: harness.NativeClaude, Deadline: time.Now().Add(time.Minute), Instructions: instructions,
		InstructionDigest: digest(), ClientConfig: testClients, Env: []string{testPathEnvironment},
		RolloutMaxBytes: 8192, Model: "claude-sonnet-4-5"}
	if err := c.Validate(time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []harness.NativeKind{"", "unknown"} {
		c.Harness = kind
		if c.Validate(time.Now()) == nil {
			t.Fatal("implicit or unknown harness accepted")
		}
	}
	c.Harness = harness.NativeClaude
	c.Options = []string{"developer_instructions=\"changed\""}
	if c.Validate(time.Now()) == nil {
		t.Fatal("Codex option reinterpreted for Claude")
	}
	c.Options = nil
	c.Env = append(c.Env, "CLAUDE_CONFIG_DIR=/untrusted")
	if c.Validate(time.Now()) == nil {
		t.Fatal("portable home override accepted")
	}
}
func TestClaudePrivateSettingsRetryIsExact(t *testing.T) {
	path := testutil.PrivateDir(t) + "/settings.json"
	value := map[string]any{claudeHooksKey: map[string]any{}}
	if err := installClaudeJSON(path, value); err != nil {
		t.Fatal(err)
	}
	if err := installClaudeJSON(path, value); err != nil {
		t.Fatal(err)
	}
	if err := installClaudeJSON(path, map[string]any{claudeHooksKey: "different"}); err == nil {
		t.Fatal("changed settings retry accepted")
	}
	if _, err := json.Marshal(value); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeStatusExplainsCompletionBarrierWithoutPayloads(t *testing.T) {
	s := server{config: config{Harness: harness.NativeClaude, ThreadID: selected},
		life: lifecycle{phase: phaseGated}, threadID: selected}
	path, _ := harness.ClaudeProjectPath(workspace, selected)
	h := &claudeHook{SessionID: selected, TranscriptPath: claudeHome + "/" + path,
		Event: claudePromptSubmit}
	s.inputGeneration = 2
	if got := s.claudeHook(h); got.Error != "" {
		t.Fatal(got.Error)
	}
	h.Event, h.ToolName, h.ToolID = claudePreTool, claudeBash, "private-tool-id"
	if got := s.claudeHook(h); got.Error != "" {
		t.Fatal(got.Error)
	}
	if got := s.status().Completion; got.Observation != pendingTools || got.PendingTools != 1 {
		t.Fatalf("pending tool diagnostic: %+v", got)
	}
	h.Event = claudePostTool
	if got := s.claudeHook(h); got.Error != "" {
		t.Fatal(got.Error)
	}
	inactive := false
	h.Event, h.StopActive = claudeStop, &inactive
	if got := s.claudeHook(h); got.Error != "" {
		t.Fatal(got.Error)
	}
	s.inputGeneration = 3
	d := s.status().Completion
	if d.Observation != inputChanged || !d.Completed || d.PromptGeneration != 2 || d.InputGeneration != 3 {
		t.Fatalf("input diagnostic: %+v", d)
	}
	encoded, err := json.Marshal(s.status())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{workspace, path, h.ToolID} {
		if strings.Contains(string(encoded), private) {
			t.Fatal("completion diagnostic disclosed a private payload")
		}
	}
	s.inputGeneration = 2
	if got := s.status().Completion; got.Observation != journalUnavailable {
		t.Fatalf("missing selected journal diagnostic: %+v", got)
	}
	h.TranscriptPath = "/foreign/private/path"
	if got := s.claudeHook(h); got.Error == "" {
		t.Fatal("foreign hook accepted")
	}
	if got := s.status().Completion; got.Rejected != "identity_conflict" {
		t.Fatalf("rejected hook diagnostic: %+v", got)
	}
}

func TestClaudeJournalDiagnosticsExposeOnlyFixedCategories(t *testing.T) {
	for _, tc := range []struct {
		err      error
		category string
	}{
		{claudeUnfinished(pendingTools), pendingTools},
		{harness.ErrClaudeUnsettled, claudeLeafOpen},
		{harness.ErrClaudeNoMessage, claudeLeafOpen},
		{errors.New("open /private/native/file: denied"), journalUnavailable},
	} {
		if got := claudeObservation(tc.err); got != tc.category {
			t.Fatalf("fixed diagnostic category: got %s, want %s", got, tc.category)
		}
	}
}

func TestClaudeApprovesOnlyAGatewayPlaceholder(t *testing.T) {
	placeholder := claudePreferences([]string{"ANTHROPIC_API_KEY=sproozi-worker-placeholder"})
	approved, _ := placeholder["customApiKeyResponses"].(map[string]any)
	if approved == nil || !reflect.DeepEqual(approved["approved"], []string{"sproozi-worker-placeholder"[6:]}) {
		t.Fatalf("placeholder not approved: %v", placeholder)
	}
	if signedIn := claudePreferences([]string{"PATH=/usr/bin"}); signedIn["customApiKeyResponses"] != nil {
		t.Fatalf("a harness signing in itself approved a key: %v", signedIn)
	}
}

// MCP tool calls, including the sproozi control connection's diagnose, pair
// like foreground Bash: an in-flight call blocks Stop, and its completion
// releases it.
func TestClaudeLifecyclePairsMCPToolsLikeForegroundBash(t *testing.T) {
	inactive := false
	for _, name := range []string{"mcp__sproozi__diagnose", fixtureMCPTool, "mcp__my-server__a_tool", "Skill"} {
		c := claudeLifecycle{}
		if err := c.accept(claudeHook{Event: claudePromptSubmit}, 1); err != nil {
			t.Fatal(err)
		}
		tool := claudeHook{Event: claudePreTool, ToolID: "toolu_mcp", ToolName: name}
		if err := c.accept(tool, 1); err != nil {
			t.Fatalf("%s start: %v", name, err)
		}
		if c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1) == nil {
			t.Fatalf("Stop with an in-flight %s call accepted", name)
		}
		if d := (&server{claude: c}).claudeCompletion(); d.Observation != pendingTools || d.PendingTools != 1 {
			t.Fatalf("in-flight MCP call diagnostic: %+v", d)
		}
		tool.Event = claudePostTool
		if err := c.accept(tool, 1); err != nil {
			t.Fatalf("%s completion: %v", name, err)
		}
		if err := c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClaudeLifecycleRefusesMalformedMCPAndUnsupportedTools(t *testing.T) {
	for _, name := range []string{"mcp__", "mcp__sproozi", "mcp__sproozi__", "mcp____diagnose",
		"mcp__a b__c", "mcp__a__c\n", "Task", "AskUserQuestion", "ScheduleWakeup", "TodoWrite", "BashOutput",
		"mcp__" + strings.Repeat("s", 300) + "__tool"} {
		c := claudeLifecycle{}
		if err := c.accept(claudeHook{Event: claudePromptSubmit}, 1); err != nil {
			t.Fatal(err)
		}
		if c.accept(claudeHook{Event: claudePreTool, ToolID: fixtureToolID, ToolName: name}, 1) == nil {
			t.Fatalf("unsupported tool %q accepted", name)
		}
	}
	// A completion must name the tool that started.
	c := claudeLifecycle{}
	_ = c.accept(claudeHook{Event: claudePromptSubmit}, 1)
	diagnose := claudeHook{Event: claudePreTool, ToolID: fixtureToolID, ToolName: "mcp__sproozi__diagnose"}
	if err := c.accept(diagnose, 1); err != nil {
		t.Fatal(err)
	}
	if c.accept(claudeHook{Event: claudePostTool, ToolID: fixtureToolID, ToolName: claudeBash}, 1) == nil {
		t.Fatal("completion for a different tool accepted")
	}
}

// A tool call that fails, such as a command that exits non-zero or an MCP
// tool that reports an error, ends with PostToolUseFailure instead of
// PostToolUse. It settles the call; an interrupted call does not.
func TestClaudeLifecycleSettlesFailedToolsButNotInterruptedOnes(t *testing.T) {
	inactive, interrupted := false, true
	for _, name := range []string{claudeBash, fixtureMCPTool} {
		c := claudeLifecycle{}
		if err := c.accept(claudeHook{Event: claudePromptSubmit}, 1); err != nil {
			t.Fatal(err)
		}
		tool := claudeHook{Event: claudePreTool, ToolID: "toolu_failed", ToolName: name}
		if err := c.accept(tool, 1); err != nil {
			t.Fatal(err)
		}
		tool.Event, tool.Interrupt = claudePostToolFailure, &interrupted
		if c.accept(tool, 1) == nil {
			t.Fatalf("interrupted %s call settled", name)
		}
		tool.Interrupt = nil
		if c.accept(tool, 1) == nil {
			t.Fatalf("%s failure without its interruption flag settled", name)
		}
		tool.Interrupt = &inactive
		if err := c.accept(tool, 1); err != nil {
			t.Fatalf("failed %s call: %v", name, err)
		}
		if c.accept(tool, 1) == nil {
			t.Fatalf("repeated %s failure accepted", name)
		}
		if err := c.accept(claudeHook{Event: claudeStop, StopActive: &inactive}, 1); err != nil {
			t.Fatal(err)
		}
	}
}

// A subagent runs within the Agent call of the turn that started it, so none
// of its hooks moves the turn, its calls or the conversation. Its failure can
// also arrive after the Agent call ended.
func TestClaudeSubagentHooksSayNothingOfTheTurn(t *testing.T) {
	active, interrupted := false, true
	other := "00000000-0000-0000-0000-000000000000"
	hook := func(session, event, tool, id, agent string) *claudeHook {
		path, _ := harness.ClaudeProjectPath(workspace, session)
		return &claudeHook{SessionID: session, TranscriptPath: claudeHome + "/" + path, Event: event, ToolName: tool,
			ToolID: id, AgentID: agent, StopActive: &active, Interrupt: &active, Prompt: "task"}
	}
	failed := hook(selected, claudePostToolFailure, "Agent", "toolu_agent", "")
	states := map[string][]*claudeHook{
		"the subagent runs": {hook(selected, claudePromptSubmit, "", "", ""),
			hook(selected, claudePreTool, "Agent", "toolu_agent", "")},
		"its call ended": {hook(selected, claudePromptSubmit, "", "", ""),
			hook(selected, claudePreTool, "Agent", "toolu_agent", ""), failed},
		"the turn ended": {hook(selected, claudePromptSubmit, "", "", ""), hook(selected, claudeStop, "", "", "")},
	}
	for name, before := range states {
		for _, event := range harness.ClaudeHookEvents {
			for _, from := range []*claudeHook{
				hook(selected, event, claudeBash, "toolu_child", "a1"),
				hook(selected, event, "Agent", "toolu_agent", "a1"),
				hook(selected, event, "WebFetch", "toolu_child", "a1"),
				hook(other, event, claudeBash, "toolu_child", "a1"),
			} {
				s := server{config: config{Harness: harness.NativeClaude, ThreadID: selected, Task: "task"},
					life: lifecycle{phase: phaseActive}}
				for _, h := range before {
					if got := s.claudeHook(h); got.Error != "" {
						t.Fatal(got.Error)
					}
				}
				want := s.claude
				want.pending = maps.Clone(s.claude.pending)
				if event == claudePostToolFailure {
					from.Interrupt = &interrupted
				}
				if got := s.claudeHook(from); got.Error != "" || !reflect.DeepEqual(s.claude, want) {
					t.Errorf("%s, then %s of %s: %q, %+v, want %+v", name, event, from.ToolName, got.Error, s.claude, want)
				}
			}
		}
	}
	// The main agent's own failure still ends the turn and its calls.
	s := server{config: config{Harness: harness.NativeClaude, ThreadID: selected}, life: lifecycle{phase: phaseActive}}
	for _, h := range append(states["the subagent runs"], hook(selected, claudeStopFailure, "", "", "")) {
		if got := s.claudeHook(h); got.Error != "" {
			t.Fatal(got.Error)
		}
	}
	if s.claude.turn != turnFailed || len(s.claude.pending) != 0 {
		t.Fatalf("the main turn's failure: %+v", s.claude)
	}
}

// A command's cd changes the directory a hook reports, not whose hook it is.
func TestClaudeHookFromASubdirectoryIsAccepted(t *testing.T) {
	s := server{config: config{Harness: harness.NativeClaude, ThreadID: selected}, life: lifecycle{phase: phaseActive}}
	path, _ := harness.ClaudeProjectPath(workspace, selected)
	h, err := readClaudeHook(strings.NewReader(`{"session_id":"` + selected + `","transcript_path":"` + claudeHome + "/" +
		path + `","cwd":"` + workspace + `/sub","hook_event_name":"UserPromptSubmit"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.claudeHook(h); got.Error != "" || s.claude.turn != turnRunning {
		t.Fatalf("%+v, %+v", got, s.claude)
	}
}
