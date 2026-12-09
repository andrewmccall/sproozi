package workspace

import (
	"strings"
	"testing"
)

// encoding/json matches a field regardless of case and keeps the later key,
// so a manifest that repeats a key in another case has two readings.
func TestManifestWithKeysThatDifferOnlyByCaseIsRefused(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, extra := range []string{
		`"Head":"` + b + `"`,
		`"HEAD":"` + b + `"`,
		`"fileſ":[]`, // U+017F LATIN SMALL LETTER LONG S folds to s
	} {
		meta := `{"version":1,"head":"` + a + `","branch":"","index":"` + a + `","format":"sha1","exclude":"",` +
			`"bundle":{"path":"repository.bundle","size":0,"mode":384,"digest":""},"files":[],` + extra + `}`
		if _, err := decodeManifest([]byte(meta), 1<<20); err == nil {
			t.Errorf("manifest with %s accepted", extra)
		}
	}
}
