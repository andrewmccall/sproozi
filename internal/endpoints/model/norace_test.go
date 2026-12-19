//go:build !race

package model

// raceDetector reports a test binary built with the race detector, under
// which sync.Pool drops a quarter of what is put back.
const raceDetector = false
