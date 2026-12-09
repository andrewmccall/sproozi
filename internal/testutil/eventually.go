package testutil

import "time"

// pollEvery is how often Eventually checks its condition.
const pollEvery = time.Millisecond

// Eventually reports whether cond holds within limit, checking it at once,
// then every millisecond, and once more at the limit. It is the wait
// for a condition the code under test exposes no event for; a test that can
// receive from a channel, or run in synctest.Test, should do that instead.
// The limit bounds a hang, not the expected time: choose it far above what
// the step takes on a loaded machine.
func Eventually(limit time.Duration, cond func() bool) bool {
	if cond() {
		return true
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if cond() {
				return true
			}
		case <-deadline.C:
			return cond()
		}
	}
}

// PassedDeadline blocks until the machine's clock, which deadlines are judged
// by, is past until.
func PassedDeadline(until time.Time) {
	// The wall clock can trail the monotonic clock timers use; 50ms covers it.
	if wait := time.Until(until) + 50*time.Millisecond; wait > 0 {
		<-time.After(wait)
	}
}
