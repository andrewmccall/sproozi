//go:build !windows

package workspace

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func inspectFilesystemPath(_ string, info os.FileInfo) (uint64, bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false, errors.New("workspace: filesystem identity unavailable")
	}
	return uint64(stat.Dev), info.Mode()&os.ModeSymlink != 0, nil //nolint:unconvert // Dev is int32 on Darwin and uint64 on Linux.
}

func capturedFileMode(info os.FileInfo, _ int64, _ bool) int64 {
	return int64(info.Mode().Perm())
}

func gitPlatformEnvironment() []string { return nil }

// freeBytes is the room that this account has in dir.
func freeBytes(dir string) (int64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return int64(s.Bavail) * int64(s.Bsize), nil //nolint:unconvert // Their types differ between systems.
}

func isFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
