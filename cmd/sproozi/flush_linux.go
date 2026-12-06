package main

import "golang.org/x/sys/unix"

// discardInput discards terminal input received but not yet read.
func discardInput(fd int) { _ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH) }
