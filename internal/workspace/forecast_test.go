package workspace

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// The forecast before a stop names what the save would leave out, in the save's own
// order: Git's history goes before a working file does (ADR 0103), so a file that the
// save keeps is never named, and the history it leaves out is.
func TestTheForecastLeavesOutWhatTheSaveDoes(t *testing.T) {
	t.Parallel()
	root := filepath.Join(testutil.PrivateDir(t), "r")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "init", "--quiet", "--template=", "-b", "main")
	history := make([]byte, 3<<20)
	_, _ = rand.Read(history)
	writeFixture(t, root, "hist.bin", history, 0o644)
	fixtureGit(t, root, "add", "hist.bin")
	fixtureGit(t, root, "-c", "maintenance.auto=false", "commit", "--quiet", "-m", "h")
	if err := os.Remove(filepath.Join(root, "hist.bin")); err != nil {
		t.Fatal(err)
	}
	work := make([]byte, 6<<20)
	_, _ = rand.Read(work)
	writeFixture(t, root, "work.bin", work, 0o644)
	listed := func(s *Snapshot) []string {
		var paths []string
		for _, o := range s.Omitted().Listed {
			paths = append(paths, o.Path)
		}
		return paths
	}
	saved := prepared(t, root, Selection{Stopped: true})
	if !slices.Contains(fileNames(saved), "work.bin") || !slices.Contains(listed(saved), gitDir) {
		t.Fatalf("the save kept %v and left out %+v", fileNames(saved), saved.Omitted())
	}
	forecast := prepared(t, root, Selection{Stopped: true, Beforehand: true})
	if !slices.Equal(listed(forecast), listed(saved)) {
		t.Fatalf("the forecast leaves out %+v, the save %+v", forecast.Omitted(), saved.Omitted())
	}
}
