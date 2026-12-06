//go:build !race

package session

// raceDetector reports a test binary built with the race detector, under
// which the slowest journal tests skip what other cases already prove.
const raceDetector = false
