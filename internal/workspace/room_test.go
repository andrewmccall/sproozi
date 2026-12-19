package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

func TestScratchForTakesTheFirstDirectoryWithRoom(t *testing.T) {
	t.Parallel()
	root := newFixture(t)
	if err := os.WriteFile(filepath.Join(root, ".git", "objects", "history"), make([]byte, 20<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		small, volume int64
		want          string
		err           error
	}{
		"room in both":         {64 << 20, 64 << 20, "small", nil},
		"room in the volume":   {16 << 20, 64 << 20, "volume", nil},
		"the volume is full":   {64 << 20, 0, "small", nil},
		"room in neither":      {16 << 20, 0, "", ErrNoRoom},
		"both as good as full": {20 << 20, 20 << 20, "", ErrNoRoom},
	} {
		free := map[string]int64{"small": tc.small, "volume": tc.volume}
		got, err := scratchFor(root, 64<<20, []string{"small", "volume"}, func(dir string) (int64, error) { return free[dir], nil })
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	if _, err := ScratchFor(root, 10<<20, []string{testutil.PrivateDir(t)}); !errors.Is(err, ErrByteLimit) {
		t.Errorf("a history over the limit: %v", err)
	}
}

// A capture that was killed leaves its copy; the next one needs its room.
func TestRemoveScratch(t *testing.T) {
	t.Parallel()
	dir := testutil.PrivateDir(t)
	for _, name := range []string{scratchPrefix + "capture-1/repo", "session/workspace"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	RemoveScratch([]string{dir})
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 1 || left[0].Name() != "session" {
		t.Fatalf("left %v: %v", left, err)
	}
}
