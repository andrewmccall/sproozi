package profile

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

// A stopped answer's saved file is bounded by the limit the client asked for,
// although the save it holds is read up to the largest volume.
func TestAStoppedFileLargerThanItsLimitIsRefused(t *testing.T) {
	t.Parallel()
	l := session.Launch{AllocationID: "alloc"}
	i := session.Incarnation{ExecutionID: "alloc", ResourceUID: "pod"}
	s := &session.Stopped{Launch: l, Incarnation: i}
	err := validateStopped(l, i, s, make([]byte, 11), 10)
	if err == nil || !strings.Contains(err.Error(), "larger than its limit") {
		t.Fatalf("an 11-byte file with a limit of 10: %v", err)
	}
}
