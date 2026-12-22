package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/google/uuid"
)

// OpenAI lists a device for each Codex installation ID, and a fresh home makes
// a new one, so the sessions of a login take theirs from its store (ADR 0049):
// as many devices as sessions ran at once, and a paired phone stays paired.

const (
	// maxInstallations bounds the IDs of one login.
	maxInstallations = 16
	// maxInstallationEntries bounds how much of the directory, which any
	// session of the login can fill, is read.
	maxInstallationEntries = 64
)

// holdInstallation takes an installation ID that no running session holds. An
// ID is an empty file named by it, and held by a lock on the open file that is
// returned, which ends with this process at the latest. Any problem returns
// nil: the session then has an ID of its own, rather than share one.
func holdInstallation(c config) (string, *os.File) {
	codex, _ := harness.Managed(harness.NativeCodex)
	if c.SignInDirectory == "" || len(codex.SignInItems) == 0 {
		return "", nil
	}
	// On Docker the store is root's and can't be opened, only passed through,
	// and the helper made the directory in it.
	name := filepath.Join(c.SignInDirectory, codex.SignInItems[0].Store)
	if err := os.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", nil
	}
	// Another session could have left a link that leads out of the store.
	named, err := os.Lstat(name)
	if err != nil || !named.IsDir() {
		return "", nil
	}
	directory, err := os.OpenRoot(name)
	if err != nil {
		return "", nil
	}
	defer func() { _ = directory.Close() }()
	if opened, err := directory.Stat("."); err != nil || !os.SameFile(named, opened) {
		return "", nil
	}
	// Two sessions that start together can want the same ID.
	for range maxInstallations {
		known, ok := installationIDs(directory)
		if !ok {
			return "", nil
		}
		for _, id := range known {
			if held := lockInstallation(directory, id, 0); held != nil {
				return id, held
			}
		}
		if len(known) >= maxInstallations {
			return "", nil
		}
		id := uuid.NewString()
		if held := lockInstallation(directory, id, os.O_CREATE|os.O_EXCL); held != nil {
			return id, held
		}
	}
	return "", nil
}

// installationIDs lists the IDs in directory, the oldest first, and removes
// what is none.
func installationIDs(directory *os.Root) ([]string, bool) {
	listing, err := directory.Open(".")
	if err != nil {
		return nil, false
	}
	defer func() { _ = listing.Close() }()
	// An empty directory is an error at its end.
	entries, _ := listing.ReadDir(maxInstallationEntries)
	var known []fs.FileInfo
	for _, entry := range entries {
		id, err := uuid.Parse(entry.Name())
		info, infoErr := entry.Info()
		if err != nil || id.String() != entry.Name() || infoErr != nil || !info.Mode().IsRegular() {
			_ = directory.Remove(entry.Name())
			continue
		}
		known = append(known, info)
	}
	slices.SortFunc(known, func(a, b fs.FileInfo) int {
		if order := a.ModTime().Compare(b.ModTime()); order != 0 {
			return order
		}
		return strings.Compare(a.Name(), b.Name())
	})
	ids := make([]string, 0, len(known))
	for _, info := range known {
		ids = append(ids, info.Name())
	}
	return ids, true
}

// lockInstallation locks the file of id, or returns nil.
func lockInstallation(directory *os.Root, id string, create int) *os.File {
	file, err := directory.OpenFile(id, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|create, 0o600)
	if err != nil {
		return nil
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() ||
		syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = file.Close()
		return nil
	}
	return file
}

// useInstallation gives this launch's home an installation ID, if one is free,
// and returns the lock to keep while Codex runs. Without one Codex makes its
// own.
func useInstallation(c config) *os.File {
	id, held := holdInstallation(c)
	if held == nil {
		return nil
	}
	if err := os.WriteFile(filepath.Join(codexHome, "installation_id"), []byte(id), 0o600); err != nil {
		_ = held.Close()
		return nil
	}
	return held
}
