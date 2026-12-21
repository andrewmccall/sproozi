package docker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A visit's record as v0.3.2 wrote it, and as builds after it wrote one with
// filesDigest, is read, and pruning goes on: no earlier record is damaged.
func TestARecordFromAnEarlierBuildIsRead(t *testing.T) {
	t.Parallel()
	p, _, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	if _, err := p.Stop(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	name := operationKey(l) + recordSuffix
	data, err := p.read(name, maxRecordBytes)
	if err != nil {
		t.Fatal(err)
	}
	for build, change := range map[string]func(map[string]any){
		// v0.3.2 wrote none of these fields.
		"v0.3.2": func(m map[string]any) { delete(m, "daemon"); delete(m, "holder"); delete(m, "adopting") },
		"after v0.3.2": func(m map[string]any) {
			delete(m, "daemon")
			delete(m, "holder")
			m["filesDigest"] = strings.Repeat("a", 64)
		},
	} {
		var record map[string]any
		if err = json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		change(record)
		earlier, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err = p.write(name, earlier); err != nil {
			t.Fatal(err)
		}
		if _, err = p.load(l); err != nil {
			t.Fatalf("a %s record: %v", build, err)
		}
		if v, err := p.visitFiles(); err != nil || len(v.damaged) != 0 {
			t.Fatalf("pruning beside a %s record: %v %v", build, v.damaged, err)
		}
	}
}
