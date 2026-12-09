package a

import "time"

// Product code may sleep; the analyzer looks only at _test.go files.
func Backoff() { time.Sleep(time.Millisecond) }
