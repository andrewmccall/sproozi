package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
)

// A damaged session is listed with its full ID, what is wrong and the command that
// removes it, and rm says what is lost.
func TestADamagedSessionSaysWhatToDo(t *testing.T) {
	const id, problem, next = "6f1c9a52-0000-4000-8000-000000000001", "x.json can't be used: EOF",
		"sproozi rm 6f1c9a52-0000-4000-8000-000000000001"
	var table bytes.Buffer
	err := writeCatalogueTable(&table, catalogue{Sessions: []catalogueRow{{ID: "a", Phase: string(home.PhaseRetained)},
		{ID: id, Phase: string(home.PhaseDamaged), Problem: problem, Next: next}}})
	s := home.Status{ID: id, Phase: string(home.PhaseDamaged), Problem: problem, Next: next}
	for _, text := range []string{table.String(), statusText(cmdStatus, s, false)} {
		if err != nil || !strings.Contains(text, id) || !strings.Contains(text, problem) ||
			!strings.HasSuffix(strings.TrimSpace(text), next) {
			t.Fatalf("%v:\n%s", err, text)
		}
	}
	if text := statusText(cmdRemove, s, false); !strings.Contains(text, "are lost") {
		t.Fatal(text)
	}
	if text := statusText(cmdRemove, s, false); strings.Contains(text, "cluster") {
		t.Fatal(text)
	}
	s.ClusterUnknown = true
	for _, want := range []string{"can't tell", "keeps running there", "sproozi ls --cluster", "kubectl get agentruns"} {
		if text := statusText(cmdRemove, s, false); !strings.Contains(text, want) {
			t.Fatalf("no %q in %s", want, text)
		}
	}
	s.Phase, s.Next = string(home.PhaseNeedsUpdate), "update Sproozi"
	if text := statusText(cmdStatus, s, false); !strings.Contains(text, s.Next) || strings.Contains(text, "sproozi rm") {
		t.Fatal(text)
	}
}
