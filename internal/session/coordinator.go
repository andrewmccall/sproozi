package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/google/uuid"
)

// Create retains a new execution and its first visit without starting it;
// Recover then prepares and activates that visit like any other destination.
// first is the epoch-1 launch whose ID becomes the execution ID. input is the
// checkpoint named by first.CheckpointDigest, or a captured Git workspace when
// the launch has no checkpoint or thread. session names the owning durable
// session when it differs from the execution. A retry must repeat the same
// launch and input; it returns the retained execution unchanged.
func (c *Coordinator) Create(first Launch, input []byte, session string) (Record, error) {
	unlock, err := c.lockSession(first.ExecutionID)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	first.Deadline = first.Deadline.UTC()
	if err = validateLaunch(first); err != nil {
		return Record{}, err
	}
	if err = validateLaunchArgs(first); err != nil {
		return Record{}, err
	}
	if first.Epoch != 1 || session != "" && (!validUUID(session) || session == first.ExecutionID) {
		return Record{}, errors.New("session: invalid first visit")
	}
	if _, ok := c.placement(first.Placement); !ok {
		return Record{}, errors.New("session: first placement unavailable")
	}
	existing, err := c.load(first.ExecutionID)
	if err == nil {
		if !SameLaunch(*existing.Operations[0].Launch, first) || existing.Session != session {
			return existing, errors.New("session: first visit conflicts with retained execution")
		}
		if retained, err := c.input(existing, first); err != nil || string(retained) != string(input) {
			return existing, errors.Join(errors.New("session: first visit input conflicts"), err)
		}
		return existing, nil
	}
	if !os.IsNotExist(err) {
		return Record{}, err
	}
	r := Record{Version: JournalVersion, ID: first.ExecutionID, Session: session, Harness: first.Harness,
		ThreadID: first.ThreadID, InstructionDigest: first.InstructionDigest,
		IncludeIgnored: append([]string(nil), first.IncludeIgnored...), HarnessArgs: append([]string(nil), first.HarnessArgs...),
		Login: first.Login, RemoteName: first.RemoteName, Deadline: first.Deadline,
		Ceiling: cloneAllowances(first.Allowances), Remaining: cloneAllowances(first.Allowances),
		PendingOperation: first.OperationID,
		Operations:       []Operation{{ID: first.OperationID, Destination: first.Placement, Launch: &first, Stage: stagePrepare}}}
	if err = c.admit(r, evCreate); err != nil {
		return Record{}, err
	}
	if roomToStart(r) != nil {
		return Record{}, errFirstVisitRoom
	}
	if first.CheckpointDigest == "" {
		r.Workspace, err = c.retainWorkspace(first.ExecutionID, input)
	} else {
		r.Checkpoint, err = c.commitCheckpoint(first.ExecutionID, input, first.Harness, first.CheckpointDigest)
		if err == nil && r.Checkpoint.Metadata.ThreadID != first.ThreadID {
			err = errors.New("session: the launch names another conversation than its checkpoint")
		}
	}
	if err != nil {
		return Record{}, err
	}
	return r, c.commit(&r, evCreate)
}

// Inspect reads the last durable snapshot; it does not turn backend
// unavailability into a new placement, stopped source, zero usage or refunded
// capacity. Journals are replaced atomically, so Inspect does not wait for an
// operation in progress, such as a move waiting for a native turn.
func (c *Coordinator) Inspect(id string) (Record, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return Record{}, err
	}
	return c.load(id)
}

// Move owns all stages and retries. Unknown stop/usage keeps the source allocation
// encumbered and blocks even destination preparation.
func (c *Coordinator) Move(ctx context.Context, id, operationID, destination string) (Record, error) {
	return c.move(ctx, id, operationID, destination, false)
}

// MoveWhole is Move for a person who can still act, as FinalizeWhole is Finalize.
func (c *Coordinator) MoveWhole(ctx context.Context, id, operationID, destination string) (Record, error) {
	return c.move(ctx, id, operationID, destination, true)
}

func (c *Coordinator) move(ctx context.Context, id, operationID, destination string, whole bool) (Record, error) {
	unlock, err := c.lockSession(id)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if !validUUID(operationID) {
		return Record{}, errors.New("session: invalid operation ID")
	}
	if _, ok := c.placement(destination); !ok {
		return Record{}, errors.New("session: destination unavailable")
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
	for i := range r.Operations {
		op := &r.Operations[i]
		if op.ID == operationID {
			if op.Finalize || op.Destination != destination {
				return r, errors.New("session: operation intent conflict")
			}
			if abandoned(r, *op) {
				return r, c.StartEnded(r)
			}
			if op.done() {
				return r, nil
			}
			return c.drive(ctx, r, i)
		}
	}
	if r, err = c.settleLate(ctx, r); err != nil {
		return r, err
	}
	if r.PendingOperation != "" {
		return r, pendingRecovery(r)
	}
	if r.Active == nil && c.PastDeadline(r) {
		// Nothing runs and nothing may start: refuse before recording intent.
		return r, ErrDeadlinePassed
	}
	if r.Active == nil && spendable(r.Remaining) != nil {
		// Nothing runs and its allowance can start nothing: refuse before
		// recording intent, as a start that ended does (ADR 0067).
		ended := refusedSpent()
		ended.Ended = true
		return r, ended
	}
	// The move's visit carries the execution's arguments; refuse them before
	// recording intent, so the session can still be stopped and removed.
	if err = harness.ValidateNativeArgs(r.Harness, r.HarnessArgs); err != nil {
		return r, err
	}
	for _, v := range r.Visits {
		if v.Launch.OperationID == operationID {
			return r, errors.New("session: operation ID reused")
		}
	}
	stage := stagePrepare
	if r.Active != nil {
		stage = stageStop
	}
	// Refuse before recording intent unless the journal keeps room for the
	// move and everything that can follow it, so stop, cancel and recover
	// always commit (ADR 0058).
	op := Operation{ID: operationID, Destination: destination, Stage: stage}
	launch := nextLaunch(r, op)
	launch.ProfileDigest = "sha256:" + strings.Repeat("0", 64)
	planned := r
	planned.Operations = append(slices.Clone(r.Operations), Operation{ID: operationID, Destination: destination, Launch: &launch})
	if roomToStart(planned) != nil {
		return r, errMoveRoom
	}
	if err = c.admitStart(ctx, destination); err != nil {
		return r, err
	}
	if err = c.refuseUnstoppable(ctx, r); err != nil {
		return r, err
	}
	if err = c.refuseDialog(ctx, r); err != nil {
		return r, err
	}
	if whole {
		if err = c.refuseOmissions(ctx, r); err != nil {
			return r, err
		}
	}
	r.Operations = append(r.Operations, op)
	r.PendingOperation = operationID
	if err = c.commit(&r, evMove); err != nil {
		return r, err
	}
	return c.drive(ctx, r, len(r.Operations)-1)
}

// Recover resumes the same journaled operation/allocation after a lost response or
// process restart. It never silently generates a replacement allocation.
func (c *Coordinator) Recover(ctx context.Context, id string) (Record, error) {
	unlock, err := c.lockSession(id)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	r, err := c.load(id)
	if err != nil {
		return r, err
	}
	if r.CancelOperation != "" {
		if r, err = c.abort(ctx, r); err == nil {
			err = stillWaiting(r)
		}
		return r, err
	}
	if r.PendingOperation == "" {
		return r, nil
	}
	ctx, finish, err := c.graceful.Begin(ctx, id)
	if err != nil {
		return r, err
	}
	defer finish()
	for i := range r.Operations {
		if r.Operations[i].ID == r.PendingOperation {
			return c.drive(ctx, r, i)
		}
	}
	return r, errors.New("session: pending operation missing")
}

// stillWaiting names what a recovery that could not finish is waiting for,
// so it never reports success while the execution stays unresolved.
func stillWaiting(r Record) error {
	switch r.Phase {
	case PhaseUnknownUsage:
		return errors.New("session: the writer stopped, but its usage is not finalized yet; " +
			"recover again once the placement can finalize it")
	case PhaseUnknownStop:
		return errors.New("session: the placement has not yet proved the writer stopped; " +
			"recover again once it is reachable")
	}
	return nil
}

func (c *Coordinator) drive(ctx context.Context, r Record, index int) (Record, error) {
	if err := ctx.Err(); err != nil {
		return r, err
	}
	var err error
	r, err = c.stopSource(ctx, r, index)
	if err != nil {
		return r, err
	}
	if r.Operations[index].Finalize {
		return c.finishFinalization(r, index)
	}
	if err = ctx.Err(); err != nil {
		return r, err
	}
	r, err = c.prepareDestination(ctx, r, index)
	if errors.Is(err, errExpired) {
		return c.abandon(ctx, r, index, nil)
	}
	if refused, ok := errors.AsType[*StartRefused](err); ok {
		// Repeating Prepare meets the same refusal: the start ends now,
		// deadline or none (ADR 0067).
		return c.abandon(ctx, r, index, refused)
	}
	if err != nil {
		return r, err
	}
	if err = ctx.Err(); err != nil {
		return r, err
	}
	r, err = c.activateDestination(ctx, r, index)
	if errors.Is(err, errExpired) {
		return c.abandon(ctx, r, index, nil)
	}
	return r, err
}

// settleLate carries a pending move or first visit whose deadline passed to
// its end before a new request is considered, so that request is never
// refused for it: either the destination did become active, or the operation
// is abandoned and the execution is idle (ADR 0060). It does nothing before
// the deadline, or for a pending stop, which a stop request continues itself.
func (c *Coordinator) settleLate(ctx context.Context, r Record) (Record, error) {
	last := len(r.Operations) - 1
	if r.PendingOperation == "" || r.Operations[last].Finalize || !c.PastDeadline(r) {
		return r, nil
	}
	return c.drive(ctx, r, last)
}

// abandoned reports an operation the deadline, or its placement's refusal,
// ended without a new visit. Only cancellation intent otherwise ends an
// operation as cancelled.
func abandoned(r Record, op Operation) bool {
	return op.Stage == stageCancelled && r.CancelOperation == ""
}

// Abandoned reports that the deadline, or its placement's refusal, ended
// operation, a move or a first visit, before its destination became active
// (ADRs 0060 and 0067). A replay of it reports StartEnded.
func (r Record) Abandoned(operation string) bool {
	for _, op := range r.Operations {
		if op.ID == operation {
			return abandoned(r, op)
		}
	}
	return false
}

// StartEnded is what a replay of an operation r ended without a new visit
// reports. The journal does not keep why it ended: past the deadline it is
// ErrDeadlinePassed, and before it, or with none, the placement refused it,
// whose reason only the original request reported (ADR 0067).
func (c *Coordinator) StartEnded(r Record) error {
	if c.PastDeadline(r) {
		return ErrDeadlinePassed
	}
	return &StartRefused{Ended: true}
}

// abandon ends a move or first visit whose deadline passed before its
// destination became active (ADR 0060), or whose placement refused it for
// good, refused (ADR 0067). It first establishes that no writer
// exists or can come to exist at the destination. When the operation has no
// launch, Prepare was never called. Otherwise a placement that fences
// unreported preparations does so; any other placement is inspected, and an
// incarnation it reports is aborted and retired as a visit with its sealed
// usage. Only then does the operation end, marked cancelled, and the
// execution become idle with its last checkpoint. If that cannot be shown,
// the record is unchanged and the error says why: the same request, or
// recover, tries again. It never records a stop it did not observe or
// refunds usage that is not sealed.
func (c *Coordinator) abandon(ctx context.Context, r Record, index int, refused *StartRefused) (Record, error) {
	r, err := c.endStart(ctx, r, index)
	if err != nil {
		if refused != nil {
			return r, fmt.Errorf("%w: %w", err, refused)
		}
		return r, err
	}
	if refused != nil {
		ended := *refused
		ended.Ended = true
		return r, &ended
	}
	return r, ErrDeadlinePassed
}

// endStart establishes that nothing runs at the destination of operation
// index, and ends it without a new visit, as abandon describes.
func (c *Coordinator) endStart(ctx context.Context, r Record, index int) (Record, error) {
	op := &r.Operations[index]
	if op.Launch != nil {
		launch := *op.Launch
		p, ok := c.placement(op.Destination)
		if !ok {
			return r, unproven("its placement is not configured", nil)
		}
		incarnation := op.Incarnation
		if aborter, fences := p.(PreparationAborter); incarnation == nil && fences {
			if err := aborter.AbortPreparation(ctx, launch); err != nil {
				return r, unproven("its preparation is not fenced", err)
			}
		} else if incarnation == nil {
			o, err := p.Inspect(ctx, launch)
			if err != nil {
				return r, unproven("it cannot be inspected", err)
			}
			if err = checkObservation(launch, o); err != nil {
				return r, unproven("its observation is invalid", err)
			}
			if o.State != PlacementAbsent {
				if !validIncarnation(o.Incarnation) {
					return r, unproven("its preparation remains unknown", nil)
				}
				incarnation = &o.Incarnation
			}
		}
		if incarnation != nil {
			o, err := p.Abort(ctx, launch, *incarnation)
			if err != nil {
				return r, unproven("it is not proven stopped", err)
			}
			if err = checkObservation(launch, o); err != nil {
				return r, unproven("its abort reported an invalid observation", err)
			}
			if o.Incarnation != *incarnation || o.State != PlacementStopped || o.Stopped == nil ||
				validateStop(launch, *incarnation, *o.Stopped) != nil {
				return r, unproven("its stop or usage is not yet finalized", nil)
			}
			if r, err = c.retainStopped(r, launch, *incarnation, *o.Stopped); err != nil {
				return r, err
			}
			r.Epoch = launch.Epoch
		}
	}
	op = &r.Operations[index]
	op.Stage = stageCancelled
	r.PendingOperation = ""
	return r, c.commit(&r, evAbandoned)
}

// unproven is abandon's refusal while the destination is not shown to hold
// no writer: what is missing, and the placement's error when it gave one.
func unproven(missing string, cause error) error {
	if cause == nil {
		return fmt.Errorf("%w: %s", ErrEndUnproven, missing)
	}
	return fmt.Errorf("%w: %s: %w", ErrEndUnproven, missing, cause)
}

// Waiting is what the last attempt to stop an execution waited for, or "" when
// none did since this coordinator started. It is the supervisor's plain text.
func (c *Coordinator) Waiting(id string) string {
	waiting, _ := c.waiting.Load(id)
	text, _ := waiting.(string)
	return text
}

func (c *Coordinator) stopSource(ctx context.Context, r Record, index int) (Record, error) {
	op := &r.Operations[index]
	if op.Stage == stageStop {
		if r.Active == nil {
			return r, errors.New("session: stop intent lacks active allocation")
		}
		source := r.Active
		p, ok := c.placement(source.Launch.Placement)
		if !ok {
			return r, errors.New("session: source placement unavailable")
		}
		// What its save does while it tries again shows where the stop waits.
		progress := checkpoint.WithProgress(ctx, func(text string) { c.waiting.Store(r.ID, text) })
		stopped, err := p.Stop(progress, source.Launch, source.Incarnation)
		if pending, ok := errors.AsType[*harness.NativeTurnPending](err); ok {
			c.waiting.Store(r.ID, pending.Waiting)
		} else {
			c.waiting.Delete(r.ID)
		}
		if errors.Is(err, harness.ErrNativeTurnPending) {
			// The writer still runs with input gated; the stop stays pending
			// and repeating it waits again.
			if r.Phase == PhaseStopping {
				return r, err
			}
			return r, errors.Join(err, c.commit(&r, evTurnPending))
		}
		if _, refused := errors.AsType[*CannotStop](err); refused {
			// The placement found it could not stop the visit before it changed anything:
			// the session stays stopping, which is known, and stopping again goes on.
			c.waiting.Store(r.ID, "the last try could not begin: "+err.Error())
			return r, err
		}
		if errors.Is(err, ErrSaveFailed) {
			// The writer is stopped and what it wrote is kept: a failed save is
			// repeated by the next stop, and leaves nothing unknown.
			c.waiting.Store(r.ID, checkpoint.Saving+": the last try failed, and stopping again goes on")
			if r.Phase == PhaseStopping {
				return r, err
			}
			return r, errors.Join(err, c.commit(&r, evSaveFailed))
		}
		fenced := fencedBy(source.Launch, source.Incarnation, stopped)
		if err != nil && (!errors.Is(err, ErrUsageUnsealed) || !fenced) {
			return r, errors.Join(err, c.commit(&r, evStopUnproven))
		}
		if !fenced {
			return r, errors.Join(errors.New("session: source stop remains unknown"), c.commit(&r, evStopUnproven))
		}
		source.ActualStopped = true
		if err != nil {
			return r, errors.Join(err, c.commit(&r, evUsageUnsealed))
		}
		if err = validateReceipt(source.Launch, source.Incarnation, stopped.Receipt); err != nil {
			return r, errors.Join(err, c.commit(&r, evUsageUnsealed))
		}
		// A harness that exited on its own may leave no new checkpoint; the
		// previous one, or the retained workspace, stays the session's state.
		if len(stopped.Checkpoint) == 0 && stopped.Exit == nil && (r.hasCheckpoint() || stopped.ThreadID != "") {
			return r, errors.New("session: graceful stop returned no checkpoint")
		}
		if stopped.Exit != nil && len(stopped.Exit.Output) > ExitOutputMax {
			return r, errors.New("session: harness exit report exceeds its bound")
		}
		cp, err := c.commitStopped(r, stopped)
		if err != nil {
			return r, err
		}
		remaining, err := subtract(r.Remaining, *stopped.Receipt)
		if err != nil {
			return r, errors.Join(err, c.commit(&r, evUsageUnsealed))
		}
		r.Visits = append(r.Visits, Visit{Launch: source.Launch, Incarnation: source.Incarnation, Receipt: stopped.Receipt, ActualStopped: true, CheckpointDigest: cp.Metadata.SHA256, Exit: stopped.Exit})
		r.Remaining = remaining
		r.ThreadID, r.Checkpoint = cp.Metadata.ThreadID, cp
		r.Active = nil
		op.Stage = stagePrepare
		if err = c.commit(&r, evStopped); err != nil {
			return r, err
		}
	}
	return r, nil
}

// commitStopped commits a stop's checkpoint, which names the conversation that the
// next visit opens, if any. A stop without a checkpoint keeps the previous one.
func (c *Coordinator) commitStopped(r Record, s Stopped) (Checkpoint, error) {
	if len(s.Checkpoint) == 0 {
		return r.Checkpoint, nil
	}
	cp, err := c.commitCheckpoint(r.ID, s.Checkpoint, r.Harness, s.CheckpointDigest)
	if err == nil && s.ThreadID != "" && cp.Metadata.ThreadID != s.ThreadID {
		err = errors.New("session: the stopped visit names another conversation than its checkpoint")
	}
	return cp, err
}

// nextLaunch is the launch of move op's destination visit, continuing r.
func nextLaunch(r Record, op Operation) Launch {
	return Launch{Harness: r.Harness, ExecutionID: r.ID, OperationID: op.ID, AllocationID: uuid.NewString(), Epoch: r.Epoch + 1, Placement: op.Destination, ThreadID: r.ThreadID, InstructionDigest: r.InstructionDigest, IncludeIgnored: append([]string(nil), r.IncludeIgnored...), HarnessArgs: append([]string(nil), r.HarnessArgs...), Login: r.Login, RemoteName: r.RemoteName, Deadline: r.Deadline, Allowances: cloneAllowances(r.Remaining), CheckpointDigest: r.Checkpoint.Metadata.SHA256}
}

// admitStart has a placement refuse a start that it can never prepare, before
// anything is stopped or recorded for it.
func (c *Coordinator) admitStart(ctx context.Context, placement string) error {
	p, _ := c.placement(placement)
	if a, ok := p.(StartAdmitter); ok {
		return a.AdmitStart(ctx)
	}
	return nil
}

func (c *Coordinator) prepareDestination(ctx context.Context, r Record, index int) (Record, error) {
	op := &r.Operations[index]
	if op.Stage == stagePrepare {
		// Before the launch is created, so an operation without one proves
		// that Prepare was never called.
		if err := c.admit(r, evPrepared); err != nil {
			return r, err
		}
		if op.Launch == nil {
			if r.Epoch == ^uint64(0) {
				return r, errors.New("session: epoch exhausted")
			}
			if !r.hasCheckpoint() && r.Workspace == "" {
				return r, errors.New("session: execution has no checkpoint to move")
			}
			// The stop that began this move may have spent the allowance:
			// no destination can start, and drive ends the move before any
			// placement is asked to prepare it.
			if spendable(r.Remaining) != nil {
				return r, refusedSpent()
			}
			// Without a kept conversation the visit starts again from the
			// retained workspace, with no thread or checkpoint.
			launch := nextLaunch(r, *op)
			if err := c.admitStart(ctx, op.Destination); err != nil {
				return r, err
			}
			digest, err := c.retainProfile(r.ID)
			if err != nil {
				return r, fmt.Errorf("session: profile: %w", err)
			}
			launch.ProfileDigest = digest
			op.Launch = &launch
			if err := c.save(r); err != nil {
				return r, err
			}
		}
		// A stored launch is checked again before it starts: its record may
		// come from an earlier release, or have been edited.
		if err := validateLaunchArgs(*op.Launch); err != nil {
			return r, err
		}
		if spendable(op.Launch.Allowances) != nil {
			return r, refusedSpent()
		}
		p, ok := c.placement(op.Destination)
		if !ok {
			return r, errors.New("session: destination placement unavailable")
		}
		observation, err := p.Inspect(ctx, *op.Launch)
		if err != nil {
			return r, err
		}
		if err = checkObservation(*op.Launch, observation); err != nil {
			return r, err
		}
		var incarnation Incarnation
		switch observation.State {
		case PlacementAbsent, PlacementPreparing:
			if err := ctx.Err(); err != nil {
				return r, err
			}
			data, err := c.input(r, *op.Launch)
			if err != nil {
				return r, err
			}
			if err = ctx.Err(); err != nil {
				return r, err
			}
			incarnation, err = p.Prepare(ctx, *op.Launch, data)
			if err != nil {
				return r, err
			}
		case PlacementPrepared:
			incarnation = observation.Incarnation
		default:
			return r, fmt.Errorf("session: preparation state remains %s", observation.State)
		}
		if !validIncarnation(incarnation) {
			return r, errors.New("session: invalid prepared incarnation")
		}
		op.Incarnation = &incarnation
		op.Stage = stageActivate
		if err = c.commit(&r, evPrepared); err != nil {
			return r, err
		}
	}
	return r, nil
}
func (c *Coordinator) activateDestination(ctx context.Context, r Record, index int) (Record, error) {
	op := &r.Operations[index]
	if op.Stage == stageActivate {
		p, ok := c.placement(op.Destination)
		if !ok {
			return r, errors.New("session: destination placement unavailable")
		}
		observation, err := p.Inspect(ctx, *op.Launch)
		if err != nil {
			// Past the deadline an uninspectable destination ends: the
			// prepared incarnation is known, and aborting it proves it
			// stopped. A placement may fail Inspect then precisely because
			// its prepared writer stopped itself at the deadline.
			if admitErr := c.admit(r, evActivated); errors.Is(admitErr, errExpired) {
				return r, admitErr
			}
			return r, err
		}
		if err = checkObservation(*op.Launch, observation); err != nil {
			return r, err
		}
		if observation.Incarnation != *op.Incarnation {
			return r, errors.New("session: destination incarnation changed")
		}
		if observation.State != PlacementActive {
			// Only an activation that already happened is recorded after the
			// deadline; whatever else the destination reports, it ends.
			if err = c.admit(r, evActivated); err != nil {
				return r, err
			}
		}
		switch observation.State {
		case PlacementPrepared:
			if err = ctx.Err(); err != nil {
				return r, err
			}
			// Activating starts the prepared harness, which an earlier
			// release may have prepared with arguments now refused.
			if err = validateLaunchArgs(*op.Launch); err != nil {
				return r, err
			}
			if err = p.Activate(ctx, *op.Launch, *op.Incarnation); err != nil {
				return r, err
			}
		case PlacementActive: // The original activation succeeded but its response was lost.
		default:
			return r, fmt.Errorf("session: activation state remains %s", observation.State)
		}
		r.Active = &Visit{Launch: *op.Launch, Incarnation: *op.Incarnation}
		r.Epoch = op.Launch.Epoch
		op.Stage = stageComplete
		r.PendingOperation = ""
		return r, c.commit(&r, evActivated)
	}
	return r, nil
}
func checkObservation(l Launch, o Observation) error {
	if !SameLaunch(l, o.Launch) {
		return errors.New("session: observation operation/allocation mismatch")
	}
	switch o.State {
	case PlacementAbsent, PlacementUnknown:
	case PlacementPreparing:
		if o.Incarnation != (Incarnation{}) && !validIncarnation(o.Incarnation) {
			return errors.New("session: observation has partial incarnation")
		}
	case PlacementPrepared, PlacementActive, PlacementStopped:
		if !validIncarnation(o.Incarnation) {
			return errors.New("session: observation missing incarnation")
		}
	default:
		return errors.New("session: invalid placement state")
	}
	return nil
}
