//go:build !linux

package reaper

import "os"

// RunInit does nothing off Linux: it reports that this process is not its
// PID namespace's init.
func RunInit(...os.Signal) (int, bool) { return 0, false }

// ReapOrphans does nothing off Linux.
func ReapOrphans() {}
