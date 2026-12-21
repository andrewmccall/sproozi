package docker

import (
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A visit whose helper an earlier build made, with the helper's own memory limit
// and not a volume's worth more, still stops and saves: the helper is checked
// against either limit, as nothing can change the volume while a visit runs.
func TestAHelperMadeWithTheEarlierMemoryLimitStillStops(t *testing.T) {
	t.Parallel()
	p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	earlier := p.config.HelperLimits.MemoryBytes
	helpers := 0
	for _, c := range f.containers {
		if strings.HasSuffix(c.Name, "-"+roleHelper) {
			c.HostConfig.Memory, c.HostConfig.MemorySwap = earlier, earlier
			helpers++
		}
	}
	if helpers != 1 {
		t.Fatalf("%d helpers", helpers)
	}
	s, err := p.Stop(t.Context(), l, i)
	if err != nil || !s.ActualStopped || len(s.Checkpoint) == 0 {
		t.Fatalf("the stop of a visit with an earlier helper: %+v %v", s.Exit, err)
	}
}

// A visit whose containers aren't what this placement made can't be stopped safely:
// the stop is refused before it changes anything, naming why, and one that goes on
// once they are put right stops and saves.
func TestAVisitWhoseContainersChangedRefusesItsStopBeforeItBegins(t *testing.T) {
	t.Parallel()
	p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	var helper *fakeContainer
	for _, c := range f.containers {
		if strings.HasSuffix(c.Name, "-"+roleHelper) {
			helper = c
		}
	}
	made := helper.HostConfig.Memory
	helper.HostConfig.Memory, helper.HostConfig.MemorySwap = made+1<<20, made+1<<20
	checked := p.CannotStop(t.Context(), l, i)
	_, stopErr := p.Stop(t.Context(), l, i)
	for name, err := range map[string]error{"the check": checked, "the stop": stopErr} {
		if refused, ok := errors.AsType[*session.CannotStop](err); !ok || !strings.Contains(refused.Error(), "helper") {
			t.Fatalf("%s of a changed helper: %v", name, err)
		}
	}
	helper.HostConfig.Memory, helper.HostConfig.MemorySwap = made, made
	if err := p.CannotStop(t.Context(), l, i); err != nil {
		t.Fatalf("check of the helper put right: %v", err)
	}
	if s, err := p.Stop(t.Context(), l, i); err != nil || !s.ActualStopped || len(s.Checkpoint) == 0 {
		t.Fatalf("the stop once the helper is put right: %v", err)
	}
}
