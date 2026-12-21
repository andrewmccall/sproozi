package docker

import (
	"strings"
	"testing"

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
