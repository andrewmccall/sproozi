package localsetup

import (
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
	if running(string(home.PhaseDamaged)) {
		t.Fatal("a damaged session keeps the service from stopping")
	}
	r = Report{}
	if checkStorage(&r, ServiceStatus{}); len(r.Checks) != 0 {
		t.Fatalf("%+v", r.Checks)
	}
}
