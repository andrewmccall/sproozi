//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package main

import "golang.org/x/sys/unix"

// fread selects the input queue for TIOCFLUSH (FREAD in sys/fcntl.h).
const fread = 1

// discardInput discards terminal input received but not yet read.
func discardInput(fd int) { _ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, fread) }
