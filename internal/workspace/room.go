package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrNoRoom matches a capture whose copy of Git's objects fits none of its
// scratch directories.
var ErrNoRoom = errors.New("workspace: no room for a copy of the Git history")

// Scratch space is counted in whole blocks, and scratchMargin is left for what
// Git writes beside the copy.
const (
	scratchBlock  = 4 << 10
	scratchMargin = 1 << 20
)

// ScratchFor returns the first of dirs with room for the copy of Git's objects
// that a capture of root makes, or ErrNoRoom. A copy larger than maxBytes is
// ErrByteLimit instead, as in the capture. A check and the capture it forecasts
// both choose with this, so they can't disagree about the room there is.
func ScratchFor(root string, maxBytes int64, dirs []string) (string, error) {
	return scratchFor(root, maxBytes, dirs, freeBytes)
}

func scratchFor(root string, maxBytes int64, dirs []string, freeBytes func(string) (int64, error)) (string, error) {
	need, size := int64(scratchMargin), int64(0)
	for _, name := range gitMetadata {
		err := filepath.WalkDir(filepath.Join(root, ".git", name), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			need += scratchBlock
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			size += info.Size()
			need += info.Size()
			if size > maxBytes {
				return ErrByteLimit
			}
			return nil
		})
		// A name that isn't there needs no room, and the capture judges the rest.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	for _, dir := range dirs {
		if free, err := freeBytes(dir); err != nil {
			return "", fmt.Errorf("workspace: %w", err)
		} else if free >= need {
			return dir, nil
		}
	}
	return "", fmt.Errorf("%w: it needs %.1f MiB", ErrNoRoom, float64(need)/(1<<20))
}

// outOfRoom reports a capture that filled its scratch directory after all.
func outOfRoom(err error) bool {
	return err != nil && (isFull(err) || strings.Contains(err.Error(), "No space left on device"))
}

// scratchPrefix names a capture's and a measurement's scratch directories.
const scratchPrefix = "sproozi-workspace-"

// RemoveScratch removes what a capture or measurement that was killed, or that
// nobody waits for any more, left in dirs.
func RemoveScratch(dirs []string) {
	for _, dir := range dirs {
		left, _ := filepath.Glob(filepath.Join(dir, scratchPrefix+"*"))
		for _, path := range left {
			_ = os.RemoveAll(path)
		}
	}
}
