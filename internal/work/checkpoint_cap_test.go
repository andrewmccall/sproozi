package work

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// An executor that runs remote work refuses a checkpoint limit over 64 MiB naming the
// setting and its highest value, not a configuration that is wrong somehow.
func TestRemoteWorkNamesItsCheckpointLimit(t *testing.T) {
	t.Parallel()
	c := fixtureConfig(t, filepath.Join(testutil.PrivateDir(t), "repository"), &fixturePlacement{})
	c.MaxCheckpointBytes, c.RetainedBytes = 128<<20, 256<<20
	err := c.validate()
	if err == nil || !strings.Contains(err.Error(), "maxCheckpointBytes") || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("a remote-work executor with a 128 MiB checkpoint limit: %v", err)
	}
}
