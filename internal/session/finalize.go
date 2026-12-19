package session

import (
	"context"
	"errors"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// dialogWait bounds the question a stop asks before it begins.
const dialogWait = 10 * time.Second

// refuseDialog refuses to begin a stop of r's active visit that would wait for
// the person, whose input the stop pauses. The caller has recorded nothing
// yet, so a refusal leaves the session as it was. The answer comes from the
// sandbox and may be missing: the stop then goes on, and a deadline that has
// passed or a cancellation never asks.
func (c *Coordinator) refuseDialog(ctx context.Context, r Record) error {
	if r.Active == nil || c.PastDeadline(r) {
		return nil
	}
	p, _ := c.placement(r.Active.Launch.Placement)
	observer, ok := p.(DialogObserver)
	if !ok {
		return nil
	}
	asking, cancel := context.WithTimeout(ctx, dialogWait)
	defer cancel()
	if waiting, err := observer.OpenDialog(asking, r.Active.Launch, r.Active.Incarnation); err == nil && waiting != "" {
		return &harness.NativeDialogOpen{Waiting: harness.NativeWaiting(waiting)}
	}
	// The request may have ended meanwhile, as when the service shuts down.
	return ctx.Err()
}

// Finalize retains an actual stopped writer, sealed usage and checkpoint without
// activating a destination. Its durable operation uses the ordinary stop/recovery
// path, so a lost reply cannot turn finalization into another placement visit.
// An idle execution is returned as it is: there is nothing to stop, so
// nothing is recorded, and a repeated stop never spends an operation.
func (c *Coordinator) Finalize(ctx context.Context, id, operationID string) (Record, error) {
	unlock, err := c.lockSession(id)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if !validUUID(operationID) {
		return Record{}, errors.New("session: invalid finalization operation")
	}
	r, err := c.load(id)
	if err != nil {
		return r, err
	}
	if r.CancelOperation != "" {
		return r, cancelled(r)
	}
	ctx, finish, err := c.graceful.Begin(ctx, id)
	if err != nil {
		return r, err
	}
	defer finish()
	for i, op := range r.Operations {
		if op.ID == operationID {
			if !op.Finalize {
				return r, errors.New("session: operation intent conflict")
			}
			if op.done() {
				return r, nil
			}
			return c.drive(ctx, r, i)
		}
	}
	if r.PendingOperation != "" {
		// A stop already in progress is the same intent: continue it.
		if last := len(r.Operations) - 1; r.Operations[last].Finalize {
			return c.drive(ctx, r, last)
		}
		// A move or first visit the deadline ended no longer blocks a stop:
		// it ends first, and the stop then has an idle execution, or the
		// destination that did become active, to finalize (ADR 0060).
		if r, err = c.settleLate(ctx, r); err != nil && !errors.Is(err, ErrStartEnded) {
			return r, err
		}
		if r.PendingOperation != "" {
			return r, pendingRecovery(r)
		}
	}
	for _, visit := range r.Visits {
		if visit.Launch.OperationID == operationID {
			return r, errors.New("session: operation ID reused")
		}
	}
	if r.Active == nil {
		// Nothing runs and nothing is pending: the execution is already
		// stopped. Recording the stop would only spend an operation.
		return r, nil
	}
	if len(r.Operations) >= maxOperations {
		return r, errors.New("session: operation retention limit reached")
	}
	if err = c.refuseDialog(ctx, r); err != nil {
		return r, err
	}
	r.Operations = append(r.Operations, Operation{ID: operationID, Finalize: true, Stage: stageStop})
	r.PendingOperation = operationID
	if err = c.commit(&r, evFinalize); err != nil {
		return r, err
	}
	return c.drive(ctx, r, len(r.Operations)-1)
}

func (c *Coordinator) finishFinalization(r Record, index int) (Record, error) {
	if r.Active != nil || r.Operations[index].Stage != stagePrepare {
		return r, errors.New("session: finalization stop remains unresolved")
	}
	r.Operations[index].Stage = stageComplete
	r.PendingOperation = ""
	return r, c.commit(&r, evFinalized)
}
