package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
)

// A stop can wait long after its command has gone. The status and the list then
// say what it waits for and how to finish it.
func TestAnUnfinishedStopSaysWhatItWaitsFor(t *testing.T) {
	const id = "4215d7d1-1111-4111-8111-111111111111"
	s := home.Status{ID: id, Phase: phaseStopping, Waiting: "the current Codex turn to complete",
		Next: "sproozi stop " + id}
	text := statusText(cmdStatus, s, false)
	for _, want := range []string{"\nWaiting    for the current Codex turn to complete",
		"\nFinish the stop with: sproozi stop 4215d7d1    Force-stop and discard it with: sproozi cancel 4215d7d1"} {
		if !strings.Contains(text, want) {
			t.Errorf("status %q lacks %q", text, want)
		}
	}
	// A service that started since doesn't know the reason, only the way out.
	s.Waiting, s.Next = "", "sproozi recover "+id
	if text = statusText(cmdStatus, s, false); strings.Contains(text, "Waiting") ||
		!strings.Contains(text, "sproozi recover 4215d7d1") {
		t.Errorf("status %q", text)
	}

	var out bytes.Buffer
	if err := writeCatalogueTable(&out, catalogue{Sessions: []catalogueRow{
		{ID: id, Phase: phaseStopping, Waiting: "the stop waits for the current Codex turn to complete",
			Next: "sproozi stop " + id},
		{ID: "5215d7d1-1111-4111-8111-111111111111", Phase: "active"}}}); err != nil {
		t.Fatal(err)
	}
	want := "\nSession 4215d7d1 is still stopping: the stop waits for the current Codex turn to complete.\n" +
		"Finish the stop with: sproozi stop 4215d7d1\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Errorf("list %q lacks %q", out.String(), want)
	}
}
