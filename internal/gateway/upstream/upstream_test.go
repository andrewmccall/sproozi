package upstream

import (
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// A GitHub, package or egress call, and the wait for a model provider's
// headers, each end before the inspected connection that carries them, in
// either gateway.
func TestTimeoutsFitTheInspectedConnection(t *testing.T) {
	for name, timeout := range map[string]time.Duration{"CallTimeout": CallTimeout, "ModelHeaderTimeout": ModelHeaderTimeout} {
		if timeout != proxytransport.MaxRequestDuration {
			t.Errorf("%s = %v, want the inspected connection's request duration %v", name, timeout,
				proxytransport.MaxRequestDuration)
		}
	}
	if CallTimeout+proxytransport.ResponseMargin > proxytransport.MaxSessionLifetime {
		t.Fatalf("call timeout %v does not fit the inspected connection", CallTimeout)
	}
}
