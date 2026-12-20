package testutil

import (
	"testing"
	"time"
)

// overtakenAttempts is how many times PassDeadline sets up before it gives up.
const overtakenAttempts = 6

// DeadlineReached reports that until has passed on the machine's wall clock or,
// if until was read from the machine and not stored since, on its monotonic
// clock. The wall clock is corrected while the monotonic one is not, so for a
// moment they disagree. A deadline that was stored, or converted to UTC, is
// judged by the wall clock and a timer by the monotonic one, so only a deadline
// ahead on both can't have decided anything yet.
func DeadlineReached(until time.Time) bool {
	monotonic, wall := untilDeadline(until)
	return min(monotonic, wall) <= 0
}

// PassedDeadline blocks until every reader sees until as passed, whichever of
// the machine's clocks it reads.
func PassedDeadline(until time.Time) {
	for {
		monotonic, wall := untilDeadline(until)
		if max(monotonic, wall) <= 0 {
			return
		}
		<-time.After(max(monotonic, wall))
	}
}

// untilDeadline is the time left before until by each of the machine's clocks:
// both are the wall clock's for an until without a monotonic reading.
func untilDeadline(until time.Time) (monotonic, wall time.Duration) {
	now := time.Now()
	return until.Sub(now), until.Round(0).Sub(now.Round(0))
}

// PassDeadline sets up work with a real deadline and returns once that
// deadline has passed by the machine's clock, which every reader on the path
// under test then sees. setUp builds fresh state whose deadline is ahead of
// now, ahead the first time, and reports that deadline and any error.
//
// Set-up that ends at or after its deadline may have been overtaken by it, so
// it is not trusted, whatever it returned: PassDeadline starts again with the
// deadline twice as far ahead as before, or as that set-up took if it took
// longer, up to six times. Set-up that fails before its deadline fails the
// test. The assertions after it never depend on the machine's speed; a slow
// machine only makes the test longer.
func PassDeadline(t testing.TB, ahead time.Duration, setUp func(ahead time.Duration) (time.Time, error)) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		began := time.Now()
		until, err := setUp(ahead)
		took := time.Since(began)
		if !DeadlineReached(until) {
			if err != nil {
				t.Fatal(err)
			}
			PassedDeadline(until)
			return
		}
		if attempt == overtakenAttempts {
			t.Fatalf("set-up took %s and outlasted a deadline %s ahead, %d times (last error: %v)", took, ahead, attempt, err)
		}
		next := 2 * max(ahead, took)
		t.Logf("set-up took %s and outlasted a deadline %s ahead; starting again with %s", took, ahead, next)
		ahead = next
	}
}
