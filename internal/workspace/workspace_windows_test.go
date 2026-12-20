//go:build windows

package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

func TestWindowsCaptureUsesIndexExecutableModeAndSafeNewFileMode(t *testing.T) {
	root := newFixture(t)
	writeFixture(t, root, "tracked-tool", []byte("tool"), 0644)
	fixtureGit(t, root, "add", "tracked-tool")
	fixtureGit(t, root, "update-index", "--chmod=+x", "tracked-tool")
	writeFixture(t, root, "untracked-tool", []byte("new"), 0755)

	taken := prepared(t, root, Selection{})
	modes := map[string]int64{}
	for _, entry := range taken.manifest.Files {
		modes[entry.Path] = entry.Mode
	}
	if modes["tracked-tool"] != 0755 || modes["untracked-tool"] != 0644 {
		t.Fatalf("captured modes=%#v", modes)
	}
	target := published(t, partsOf(t, taken))
	if stage := fixtureGit(t, target, "ls-files", "--stage", "tracked-tool"); !strings.HasPrefix(stage, "100755 ") {
		t.Fatalf("tracked executable index mode lost: %q", stage)
	}
}

func TestWindowsCaptureRejectsJunction(t *testing.T) {
	root := newFixture(t)
	target := testutil.PrivateDir(t)
	if err := os.WriteFile(filepath.Join(target, "selected"), []byte("selected"), 0600); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(root, "junction")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junction, target)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("junction setup unavailable: %v: %s", err, output)
	}
	if _, err := capture(t, root); err == nil {
		t.Fatal("accepted workspace junction")
	}
}

func TestWindowsRestoreRejectsJunctionParent(t *testing.T) {
	parts := partsOf(t, prepared(t, newFixture(t), Selection{}))
	realParent := testutil.PrivateDir(t)
	junction := filepath.Join(testutil.PrivateDir(t), "junction")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junction, realParent)
	if output, junctionErr := cmd.CombinedOutput(); junctionErr != nil {
		t.Skipf("junction setup unavailable: %v: %s", junctionErr, output)
	}
	if _, err := Publish(t.Context(), sourceOf(parts), filepath.Join(junction, "restored"), testLimit); err == nil {
		t.Fatal("restored through junction parent")
	}
	if entries, readErr := os.ReadDir(realParent); readErr != nil || len(entries) != 0 {
		t.Fatalf("junction target changed: entries=%v err=%v", entries, readErr)
	}
}
