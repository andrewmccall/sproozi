package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// stateDirectories checks home and each directory of relative under it. A directory it cannot reach is
// classified by stateFileError; a link or a non-directory is refused with
// unsafe.
func stateDirectories(home, relative string, unsafe string) error {
	dir := home
	for i, step := range append([]string{""}, strings.Split(filepath.ToSlash(relative), "/")...) {
		if i > 0 {
			if step == "" || step == "." {
				continue
			}
			dir = filepath.Join(dir, step)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return stateFileError(err)
		}
		// An Lstat of a link reports no directory, so the link test adds
		// nothing on Unix. It stays as the guard every native walk writes
		// (codex_state.go too), stating the intent, and costs no call.
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return refusedState(errors.New(unsafe))
		}
	}
	return nil
}

// journalRow is one row of a harness's own journal. A field that is absent or
// of another type reads as its zero value, so a row's shape never refuses the
// journal: only rows that bear on a turn do, and any client release or
// ordinary command can add others (ADR 0099).
type journalRow map[string]json.RawMessage

func (r journalRow) text(key string) (value string) {
	_ = json.Unmarshal(r[key], &value)
	return value
}

func (r journalRow) flag(key string) (value bool) {
	_ = json.Unmarshal(r[key], &value)
	return value
}

func (r journalRow) object(key string) (value journalRow) {
	_ = json.Unmarshal(r[key], &value)
	return value
}
