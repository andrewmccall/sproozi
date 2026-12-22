package docker

import (
	"strings"
	"testing"
)

// The refusal of a start in an earlier release's image names the commands that select a
// newer one, not a hand edit of config.json, which the service refuses.
func TestTheOlderImageRefusalNamesImagesPrepare(t *testing.T) {
	t.Parallel()
	reason := errOlderImage.Reason
	if !strings.Contains(reason, "sproozi images prepare --image") || strings.Contains(reason, "config.json") {
		t.Fatalf("refusal: %s", reason)
	}
}
