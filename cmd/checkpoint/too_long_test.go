package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A helper that ends at once because it hangs past its time still gives the folders
// that it opened their modes back: no stop that fails changes them.
func TestAHelperThatTakesTooLongGivesModesBack(t *testing.T) {
	root := testutil.PrivateDir(t)
	shut := filepath.Join(root, "shut")
	if err := os.Mkdir(shut, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shut, 0o700) })
	_, restore := workspace.OpenDirectories(t.Context(), root, false)
	defer restore()
	if info, err := os.Stat(shut); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("it was not opened: %v, %v", info, err)
	}
	_ = (command{}).tooLong([]string{checkpoint.CheckCommand}, io.Discard)
	if info, err := os.Stat(shut); err != nil || info.Mode().Perm() != 0 {
		t.Errorf("it was left as %v, %v", info.Mode(), err)
	}
}
