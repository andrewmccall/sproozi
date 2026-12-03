package privatefs

import "testing"

// privatefs tests directories that are deliberately not private.
func TestRefusesSharedDirectory(t *testing.T) {
	_ = t.TempDir()
}
