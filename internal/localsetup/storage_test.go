package localsetup

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
)

// doctor's advice for a damaged session is the command that removes it, and a
// service with one still stops and starts.
func TestDoctorNamesTheWayOutOfADamagedSession(t *testing.T) {
	var r Report
	checkStorage(&r, ServiceStatus{CleanupHeld: "held", sessions: []home.Status{{ID: "a", Phase: string(home.PhaseRetained)},
		{ID: "b", Phase: string(home.PhaseDamaged), Problem: "b.json can't be used: EOF", Next: "sproozi rm b"}}})
	if len(r.Checks) != 1 || r.Checks[0].OK || r.Checks[0].Next != "sproozi rm b" {
		t.Fatalf("%+v", r.Checks)
	}
	r = Report{}
	checkStorage(&r, ServiceStatus{CleanupHeld: "held", sessions: []home.Status{{ID: "c",
		Phase: string(home.PhaseNeedsUpdate), Problem: "c.json is whole", Next: "update Sproozi"}}})
	if len(r.Checks) != 1 || r.Checks[0].Next != "update Sproozi" || strings.Contains(r.Checks[0].Detail, "damaged") {
		t.Fatalf("%+v", r.Checks)
	}
	if running(string(home.PhaseDamaged)) || running(string(home.PhaseNeedsUpdate)) ||
		running(string(home.PhaseUnusable)) {
		t.Fatal("a damaged session keeps the service from stopping")
	}
	r = Report{}
	if checkStorage(&r, ServiceStatus{}); len(r.Checks) != 0 {
		t.Fatalf("%+v", r.Checks)
	}
}

// A session that only a newer release can use is never to be removed for its image.
func TestAnImageANewerReleasesSessionNeeds(t *testing.T) {
	uses := home.ImageUses(home.Config{}, []home.Status{{ID: "c", Phase: string(home.PhaseNeedsUpdate)}})
	if next := (&ImageInUseError{Uses: uses}).Next(); len(uses) != 1 || !strings.Contains(next, "sproozi ls") ||
		strings.Contains(next, "rm") {
		t.Fatalf("%+v: %s", uses, next)
	}
	uses = append(uses, home.ImageUse{ID: "b", Command: "rm"})
	if next := (&ImageInUseError{Uses: uses}).Next(); !strings.Contains(next, "sproozi ls") ||
		!strings.Contains(next, "sproozi rm b") || strings.Contains(next, "rm c") {
		t.Fatal(next)
	}
}

// What stays running without the service is said, though nothing can stop it first.
func TestAStoppedServiceNamesWhatStillRuns(t *testing.T) {
	got := stillRunning([]home.Status{{ID: "a", Phase: "active"}, {ID: "b", StillRunning: true}})
	if len(got) != 1 || got[0] != "b" {
		t.Fatal(got)
	}
}
