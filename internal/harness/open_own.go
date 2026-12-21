package harness

import (
	"errors"
	"io/fs"
	"os"
)

// openOwn opens a chat file to read it. The supervisor and the helper run as the
// agent's user, who owns the files: one that the agent closed to that user is
// opened for the moment it takes, and its mode given back, so that a mode never
// holds a stop and a read never leaves a change behind.
func openOwn(name string) (*os.File, error) { return OpenOwn(name, os.O_RDONLY) }

// OpenOwn is openOwn with the flags a reader needs, such as O_NOFOLLOW.
func OpenOwn(name string, flag int) (*os.File, error) {
	file, err := os.OpenFile(name, flag, 0)
	if !errors.Is(err, fs.ErrPermission) {
		return file, err
	}
	info, statErr := os.Lstat(name)
	if statErr != nil || !info.Mode().IsRegular() {
		return file, err
	}
	mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	if os.Chmod(name, mode|0o400) != nil {
		return file, err
	}
	// What is open stays readable when its mode is given back.
	file, err = os.OpenFile(name, flag, 0)
	return file, errors.Join(err, os.Chmod(name, mode))
}
