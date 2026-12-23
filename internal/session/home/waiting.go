package home

import (
	"context"
	"errors"
	"time"

	"github.com/andrewmccall/sproozi/internal/work"
)

// startPause is the pause between two rounds of a move or recover whose
// session waits for its sandbox at a cluster.
const startPause = 2 * time.Second

// untilStarted repeats round, one attempt of a move or recover, for as long as
// the start it makes waits for its sandbox (ADR 0105). Each round is a replay
// of the same operation. Between rounds nothing is locked, so a cancel is
// answered at once and the next round meets what it left.
func (s *Service) untilStarted(ctx context.Context, id string, round func() (Status, error)) (Status, error) {
	defer s.starts.Forget(id)
	for {
		status, err := round()
		unknown := work.UnknownOutcome(err) && !errors.Is(err, ErrRejected)
		if !s.starts.CarryOn(id, err, unknown, time.Now()) {
			return status, err
		}
		select {
		case <-ctx.Done():
			return status, err
		case <-time.After(startPause):
		}
	}
}

// withWaiting adds to a starting session's status why it waits.
func (s *Service) withWaiting(status Status) Status {
	status.Waiting = s.starts.Reason(status.ID)
	return status
}
