package destination_test

import (
	"os"
	"testing"

	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
)

// TestMain clears the proxy variables, so a developer's own HTTPS_PROXY never
// routes or changes the outgoing clients these tests build.
func TestMain(m *testing.M) {
	upstreamtest.ClearProxyEnvironment()
	os.Exit(m.Run())
}
