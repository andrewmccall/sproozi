package main

import "golang.org/x/sys/windows"

// discardInput discards console input received but not yet read.
func discardInput(fd int) { _ = windows.FlushConsoleInputBuffer(windows.Handle(fd)) }
