package placement

import (
	"strings"
	"testing"
)

// A retained record that builds after v0.3.2 wrote with filesDigest is read, as v0.3.2's.
func TestARetainedRecordFromAnEarlierBuildIsRead(t *testing.T) {
	t.Parallel()
	for build, data := range map[string]string{
		"v0.3.2":       `{"launch":{},"reference":{},"nativeQuiet":true}`,
		"after v0.3.2": `{"launch":{},"reference":{},"filesDigest":"` + strings.Repeat("a", 64) + `","nativeQuiet":true}`,
	} {
		var r retained
		if err := decode([]byte(data), &r); err != nil {
			t.Errorf("a %s record: %v", build, err)
		}
	}
}
