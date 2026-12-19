package testutil

import (
	"testing"
	"testing/synctest"
	"time"
)

// Set-up that takes far longer than its first deadline gets one it can meet
// from the time it took, not after a number of doublings that depends on the
// machine.
func TestPassDeadlineLearnsHowLongSetUpTakes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		var until time.Time
		PassDeadline(t, time.Millisecond, func(ahead time.Duration) (time.Time, error) {
			attempts++
			until = time.Now().Add(ahead)
			time.Sleep(100 * time.Millisecond)
			return until, nil
		})
		if attempts != 2 || !DeadlineReached(until) {
			t.Fatalf("returned after %d attempts, deadline reached: %v", attempts, DeadlineReached(until))
		}
	})
}
