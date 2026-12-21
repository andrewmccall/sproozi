package main

import (
	"context"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
)

// The holder does nothing but wait: it ends by itself at its deadline, and one with
// no deadline only when it is told to.
func TestTheHolderEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	if err := keepUntil(t.Context(), deadline.At(time.Now().Add(-time.Second))); err == nil {
		t.Error("a holder started past its deadline")
	}
	if err := keepUntil(t.Context(), deadline.At(time.Now().Add(20*time.Millisecond))); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- keepUntil(ctx, deadline.Deadline{}) }()
	select {
	case err := <-ended:
		t.Fatalf("a holder with no deadline ended by itself: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}
