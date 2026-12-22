package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
)

const stoppingID = "4215d7d1-1111-4111-8111-111111111111"

// A stop can wait long after its command has gone. The status and the list then
// say what it waits for and how to finish it. A stop that has no reason may
// simply be running.
func TestAnUnfinishedStopSaysWhatItWaitsFor(t *testing.T) {
	const finish = "\nFinish the stop with: sproozi stop 4215d7d1"
	for name, tc := range map[string]struct{ waiting, status, list string }{
		"gave up waiting": {"the current Codex turn to complete",
			"\nWaiting    for the current Codex turn to complete" + finish +
				"    Force-stop and discard it with: sproozi cancel 4215d7d1",
			"\nSession 4215d7d1 is still stopping: the stop waits for the current Codex turn to complete." + finish + "\n"},
		"untrusted text": {"a\x1b]0;b", "\nWaiting    for a?]0;b" + finish +
			"    Force-stop and discard it with: sproozi cancel 4215d7d1",
			"\nSession 4215d7d1 is still stopping: the stop waits for a?]0;b." + finish + "\n"},
		"in progress": {"", "\nIf the stop takes long, continue it with: sproozi stop 4215d7d1",
			"\nSession 4215d7d1 is stopping.\nIf the stop takes long, continue it with: sproozi stop 4215d7d1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			s := home.Status{ID: stoppingID, Phase: phaseStopping, Waiting: tc.waiting, Next: "sproozi stop " + stoppingID}
			if text := statusText(cmdStatus, s, false); !strings.HasSuffix(text, tc.status) {
				t.Errorf("status %q lacks %q", text, tc.status)
			}
			if text := listText(t, catalogueRow{ID: stoppingID, Phase: phaseStopping,
				Waiting: localWaiting(tc.waiting), Next: s.Next}); !strings.HasSuffix(text, tc.list) {
				t.Errorf("list %q lacks %q", text, tc.list)
			}
		})
	}
}

func listText(t *testing.T, rows ...catalogueRow) string {
	t.Helper()
	var out bytes.Buffer
	if err := writeCatalogueTable(&out, catalogue{Sessions: rows}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// The list says the same of a cluster's session. A task can't be stopped, so it
// names no command for one whose answer is being recorded.
func TestTheListSaysHowAClustersStopGoesOn(t *testing.T) {
	const reason = "the stop waits for the current Codex turn to complete; run stop again to keep waiting"
	for name, tc := range map[string]struct {
		mode    work.Mode
		problem string
		want    string
	}{
		"gave up waiting": {work.ModeInteractive, reason, "Session 4215d7d1 is still stopping: " + reason +
			".\nFinish the stop with: sproozi stop 4215d7d1 --context dev\n"},
		"another problem": {work.ModeInteractive, "the executor's model changed", "Session 4215d7d1 is stopping.\n" +
			"If the stop takes long, continue it with: sproozi stop 4215d7d1 --context dev\n"},
		"a task": {work.ModeTask, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			serveFakeExecutor(t, work.View{ID: stoppingID, Mode: tc.mode, ExecutionID: stoppingID,
				AllocationID: stoppingID, Phase: work.Phase(phaseStopping), Problem: tc.problem})
			target, err := resolveRemote(t.Context(), "dev", "")
			if err != nil {
				t.Fatal(err)
			}
			target.Context = "dev"
			q := &options{context: "dev", cluster: true}
			found := q.discoverRemote(t.Context(), target)
			if found.err != nil || len(found.rows) != 1 {
				t.Fatalf("listed %+v, %v", found.rows, found.err)
			}
			text := listText(t, found.rows...)
			if tc.want == "" && strings.Contains(text, "sproozi stop") || !strings.HasSuffix(text, tc.want) {
				t.Errorf("list %q, want %q", text, tc.want)
			}
		})
	}
}
