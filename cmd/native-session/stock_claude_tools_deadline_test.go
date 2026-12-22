package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A deadline while a call of any of Claude Code's tools runs keeps the
// conversation with its turn marked as cut. The client resumes it with the
// prompt, and works again.
func TestStockClaudeToolsAreSavedAtTheirDeadline(t *testing.T) {
	calls := claudeToolCalls()
	for _, tool := range harness.ClaudeTools {
		t.Run(tool, func(t *testing.T) {
			m := newToolModel(t, map[string][]claudeCall{stockFirstPrompt: calls[tool],
				stockResumedPrompt: calls[toolEdit]},
				claudeCall{claudeBash, map[string]any{"command": "echo child", stockDescription: "fixture"}})
			hold := filepath.Join(testutil.PrivateDir(t), "hold")
			writeTree(t, filepath.Dir(hold), map[string]string{"hold": ""})
			held := tool
			if tool == toolAgent {
				held = ""
			}
			visit, _ := toolSession(t, m, held, hold)
			homes := stockHomes(t, 2)
			v := visit(homes[0], "")
			v.submit(t, stockFirstPrompt)
			// Claude Code writes its journal a moment after a turn starts.
			journal := stockSession{journals: "projects/*/*.jsonl"}
			if !testutil.Eventually(60*time.Second, func() bool {
				return callRunning(v.s, tool) && (tool != toolAgent || m.asked() > 1) &&
					journal.wrote(v, `"name":"`+tool+`"`)
			}) {
				t.Fatalf("the call did not start: %+v", *v.s.claudeCompletion())
			}
			state, thread := saveAtDeadline(t, v, homes[1])
			if state.Interrupted() == "" {
				t.Fatal("the cut turn was saved as complete")
			}
			if err := os.Remove(hold); err != nil {
				t.Fatal(err)
			}
			v = resumeStock(t, stockSession{kind: harness.NativeClaude,
				visit: func(_ *testing.T, home, thread string) stockVisit { return visit(home, thread) }}, homes[1], thread)
			v.submit(t, stockResumedPrompt)
			if !testutil.Eventually(60*time.Second, func() bool {
				return strings.Contains(m.request(stockResumedPrompt), "has been updated") && stockEnded(v.s) == nil
			}) {
				t.Fatalf("the resumed turn did not end: %+v", *v.s.claudeCompletion())
			}
			request := m.request(stockResumedPrompt)
			if !strings.Contains(request, stockFirstPrompt) || !slices.Contains(callsIn(request), toolEdit) {
				t.Fatal("the resumed request lacks the cut turn's prompt or its own edit")
			}
			boundQuiesce(t, 45*time.Second)
			if r := v.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" {
				t.Fatalf("stop of the resumed visit: %+v", r)
			}
			if _, err := ordinaryCapture(t, v.s, homes[1], thread); err != nil {
				t.Fatal(err)
			}
		})
	}
}
