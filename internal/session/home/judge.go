package home

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// verdict is what a file that can't be used means for its session. Only judge makes
// one, and only its PhaseDamaged lets rm delete the session.
type verdict struct {
	phase   Phase
	problem string
	// fix is the command or step that makes the file usable, or "" if unknown.
	fix string
}

// updateFirst gets out of a session with a whole file that this release refuses.
const updateFirst = "update Sproozi"

// judge says what it means that the file at path, an entry, a journal or a checkpoint
// or workspace named after its digest, gave err. The file is damaged only on proof that
// its content is lost: it is missing, or its bytes were read and are empty, not valid,
// of an earlier version or not those of its digest. Whatever else is wrong, known or
// not, the content may be whole.
func judge(path string, err error) verdict {
	lost := func(why string) verdict { return verdict{phase: PhaseDamaged, problem: path + " " + why} }
	unusable := func(err error, fix string) verdict {
		return verdict{phase: PhaseUnusable, problem: fmt.Sprintf("%s can't be used: %v", path, err), fix: fix}
	}
	data, readErr := readPrivate(path, MaxCheckpointBytes)
	if readErr != nil {
		if missing(path) {
			return lost("is missing")
		}
		return unusable(readErr, privatefs.Remedy(path))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return lost("is empty")
	}
	name, kind, _ := strings.Cut(filepath.Base(path), ".")
	var refused error
	switch {
	case validDigest(name):
		if fmt.Sprintf("%x", sha256.Sum256(data)) != name {
			return lost("is damaged: its content doesn't match its digest")
		}
		if kind == "workspace" {
			_, refused = workspace.Inspect(data, MaxCheckpointBytes)
		} else {
			_, refused = checkpoint.Inspect(data, MaxCheckpointBytes)
		}
	case !json.Valid(data):
		return lost("is cut short or isn't valid JSON")
	default:
		known := catalogVersion
		if _, refused = parseCatalog(name, data); filepath.Base(filepath.Dir(path)) == journalDirectory {
			known = session.JournalVersion
			_, refused = session.ParseJournal(name, data)
		}
		var head struct {
			Version int    `json:"version"`
			ID      string `json:"id"`
		}
		// A head of another form is refused below.
		headErr := json.Unmarshal(data, &head)
		switch {
		case headErr == nil && head.Version > 0 && head.Version < known:
			return lost(fmt.Sprintf("is of version %d, which Sproozi no longer reads", head.Version))
		case headErr == nil && head.Version == known && head.ID != name:
			return unusable(fmt.Errorf("it is the file of %q", head.ID), "restore the file from a backup")
		}
	}
	if refused != nil {
		return verdict{phase: PhaseNeedsUpdate, fix: updateFirst, problem: fmt.Sprintf(
			"%s is whole, but this release can't use it, so a newer one probably wrote it: %v", path, refused)}
	}
	return unusable(err, "")
}

// missing reports that nothing has path's name in a folder that is there.
func missing(path string) bool {
	_, err := os.Lstat(path)
	if !os.IsNotExist(err) {
		return false
	}
	folder, err := os.Stat(filepath.Dir(path))
	return err == nil && folder.IsDir()
}
