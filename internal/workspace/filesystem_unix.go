//go:build !windows

package workspace

import (
	"errors"
	"os"
	"syscall"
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

// isMachineError reports a failure of this machine rather than of what it read.
func isMachineError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}
