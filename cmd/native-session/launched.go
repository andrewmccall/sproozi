package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// launch is when the harness started, and how long each conversation file was
// then. Nothing that those rows began can still run: whatever ran it has ended. An
// earlier visit may have left a turn without its end in any of its conversations.
type launch struct {
	at time.Time
	// lengths are by path below the harness's home, with slashes.
	lengths map[string]int64
}

func newLaunch(home string, kind harness.NativeKind) launch {
	l := launch{lengths: map[string]int64{}}
	if h, err := harness.Managed(kind); err == nil {
		for _, root := range h.Chats.Roots {
			_ = fs.WalkDir(os.DirFS(home), root, func(name string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() || path.Ext(name) != ".jsonl" {
					return nil
				}
				if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
					l.lengths[name] = info.Size()
				}
				return nil
			})
		}
	}
	l.at = time.Now()
	return l
}

// interrupted is the turn without an end that a conversation's rows close with, if
// it was there at the launch. of returns the turn that such rows leave unended.
func (l launch) interrupted(name string, rows []byte, of func(rows []byte) string) string {
	before := l.lengths[filepath.ToSlash(name)]
	if before == 0 || before > int64(len(rows)) {
		return ""
	}
	turn := of(rows)
	if turn == "" || before < int64(len(rows)) && of(rows[:before]) != turn {
		return ""
	}
	return turn
}

// elsewhere is a conversation other than the open one in which something runs.
type elsewhere struct {
	error
	path string
}

func (e elsewhere) Unwrap() error { return e.error }

// nameOf is how the conversation that err is about began, for a person to find it:
// the agent's text, quoted.
func (s *server) nameOf(home string, err error) string {
	var other elsewhere
	h, kindErr := harness.Managed(s.config.Harness)
	if kindErr != nil || !errors.As(err, &other) {
		return ""
	}
	data, _, readErr := readNativeFile(home, other.path, s.config.RolloutMaxBytes)
	if readErr != nil {
		return ""
	}
	if title := h.Chats.Title(bytes.NewReader(data)); title != "" {
		return ": " + strconv.Quote(title)
	}
	return ""
}
