package home

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

// The limits these tests set are small, so the artifacts they cross them with
// are too: the code compares sizes, and a 40 MiB random file costs seconds on
// a CI machine without showing anything a 320 KiB one does not.
const (
	// lowLimit stands in for a home's checkpoint limit that is below the cluster's,
	// homeLimit scaled down 128 times with the sizes below.
	lowLimit = homeLimit / 128
	// underLowLimit is a session that fits lowLimit, and overLowLimit one that does not.
	underLowLimit = 32 << 10
	overLowLimit  = 320 << 10
)

// artifactOf is a checkpoint of a session whose files hold about size random
// bytes, so that no two have the same digest.
func artifactOf(t *testing.T, size int) ([]byte, string) {
	t.Helper()
	repo, _, _ := testWorkspace(t)
	content := make([]byte, size)
	_, _ = rand.Read(content)
	if err := os.WriteFile(filepath.Join(repo, "large.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return testArtifact(t, repo)
}
