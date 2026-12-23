package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// ErrUncapturable marks a capture failure that is the fenced visit's own
// native state: the capture helper refused it (checkpoint.ExitStateRefused),
// or what it returned is not a checkpoint of the visit's conversation that
// validates. The writer is fenced, so capturing again finds the same state.
// It is the only capture failure a stop may fall back from (FallsBack).
var ErrUncapturable = errors.New("session: the captured native state does not validate")

// FallsBack reports whether a stop whose capture failed with err keeps
// onCaptureFailure, as StopKeeps returned it, instead of failing. Only a
// failure of the captured state itself does, and only while the stop's
// context has not ended: a capture cut off by the stop's bound or an abort,
// a helper or exec failure and a storage failure all fail the stop, so its
// retry captures again.
func FallsBack(ctx context.Context, err error, onCaptureFailure Kept) bool {
	return onCaptureFailure != 0 && ctx.Err() == nil && errors.Is(err, ErrUncapturable)
}

// Kept is what a stopped visit leaves its session (ADR 0083). A placement saves
// it with everything that follows from it, and a repeated stop doesn't decide
// again. Zero: not decided.
type Kept int

const (
	// KeptCapture is a new checkpoint captured from the stopped visit.
	KeptCapture Kept = iota + 1
	// KeptInput is the checkpoint a resumed visit started from: nothing the
	// visit did is kept.
	KeptInput
	// KeptWorkspace is no checkpoint at all: a first visit leaves the
	// workspace it started from, which the execution retains.
	KeptWorkspace
	// KeptFiles is what an interactive visit leaves when its conversation cannot
	// be kept or it had none: the workspace as it was on disk, with the
	// conversation it started from, if any (ADR 0101).
	KeptFiles
)

// VisitEnd is what a placement knows, once a visit's writer is fenced, about
// how the visit ended.
type VisitEnd struct {
	// First is a first visit, started from a workspace rather than a
	// checkpoint.
	First bool
	// Turnless is a first visit whose stop reported no conversation (ADR
	// 0032).
	Turnless bool
	// Exited is a harness that ended by itself or at its deadline before the
	// stop's graceful handoff (ADR 0038).
	Exited bool
	// ProvesCompletion is a harness whose own state shows that its last turn
	// completed, so a stopped container may still be captured (ADR 0011).
	ProvesCompletion bool
	// Conversation is a native conversation the visit is known to have: the
	// resumed one, or the one a first visit bound.
	Conversation bool
	// Interactive is a session's visit rather than a task's.
	Interactive bool
}

// StopKeeps decides what a stopped visit keeps, the same way for every
// placement. keep is what the stop keeps before any capture. When keep is
// KeptCapture, onCaptureFailure is what the stop keeps instead if the
// captured state does not validate (FallsBack), or zero when every capture
// failure fails the stop, so its retry captures again.
//
// A graceful stop proved its turn complete, so it captures. An interactive
// visit that had no conversation, however it ended, keeps its files.
//
// An interactive visit whose agent ended in any other way, because the person
// quit it, its deadline passed or it crashed, is captured as it was whatever its
// harness: the writer is fenced, and a last turn without an end is kept as
// interrupted, never as completed. When its conversation does not validate, it
// keeps its files all the same (ADR 0101), as after a graceful stop.
//
// A task must prove its result, and a harness that exited proved nothing by
// stopping: a task's visit is captured only when its own state proves completion
// and it had a conversation, and even then a captured state that does not
// validate keeps what the visit started from rather than failing the stop for
// ever. The exit then says what is lost (Exit.CouldNotSave). The capture helper
// reports such a refusal with its own exit code, which each placement maps onto
// ErrUncapturable.
func StopKeeps(e VisitEnd) (keep, onCaptureFailure Kept) {
	start := e.start()
	switch {
	case e.Exited && e.Interactive && e.Conversation:
		return KeptCapture, KeptFiles
	case e.Interactive && (e.Exited || e.Turnless):
		return KeptFiles, start
	case e.Turnless:
		return start, 0
	case e.Exited && (!e.ProvesCompletion || !e.Conversation):
		return start, 0
	case e.Interactive:
		return KeptCapture, KeptFiles
	}
	return KeptCapture, start
}

// Keep captures what a fenced visit keeps, by StopKeeps and FallsBack, and
// returns it. capture is called with KeptCapture or KeptFiles; what is left is
// what the visit started from, which needs no capture. discarded hears of each
// capture the stop gives up for next.
func Keep(ctx context.Context, e VisitEnd, capture func(Kept) error, discarded func(next Kept, err error)) (Kept, error) {
	keep, next := StopKeeps(e)
	for keep == KeptCapture || keep == KeptFiles {
		err := capture(keep)
		if err == nil {
			return keep, nil
		}
		if !FallsBack(ctx, err, next) {
			return 0, err
		}
		discarded(next, err)
		keep, next = next, e.start()
	}
	return keep, nil
}

// start is what the visit started from.
func (e VisitEnd) start() Kept {
	if e.First {
		return KeptWorkspace
	}
	return KeptInput
}

// String names k for a log line.
func (k Kept) String() string {
	switch k {
	case KeptCapture:
		return "conversation and files"
	case KeptInput:
		return "checkpoint it started from"
	case KeptWorkspace:
		return "workspace it started from"
	case KeptFiles:
		return "files it left"
	}
	return "nothing"
}

// UnendedTurn is the turn that a capture of l's visit accepts without an end, and
// marks as interrupted: any of an interactive session, whose agent has ended, and
// none of a task, which must prove its result.
func (l Launch) UnendedTurn() harness.UnendedTurn {
	if l.Task != "" {
		return ""
	}
	return harness.AnyTurn
}

// SaveGrace is how long after its deadline an interactive session's checkpoint
// helper, and on a cluster its sandbox, is kept so its work can be saved (ADR
// 0100, ADR 0101). The helper, every placement and the cluster's controller use
// it. It is counted from the deadline, so nothing restarts or extends it, except
// that the helper doesn't count time its computer slept (deadline.Held). The
// controller does.
const SaveGrace = deadline.SaveGrace

// SaveBy is when the checkpoint helper of a visit with that deadline ends by
// itself: never without one, SaveGrace after an interactive session's, and at a
// task's own deadline.
func SaveBy(until time.Time, task string) deadline.Deadline {
	if until.IsZero() || task != "" {
		return deadline.At(until)
	}
	return deadline.At(until.Add(SaveGrace))
}

// saveSettle is how long after SaveGrace the helper is certain to be seen ended,
// so that a stop finishes without it.
const saveSettle = 30 * time.Second

// LateStops is what one process remembers of the stops it repeats after their
// deadline.
type LateStops struct {
	// seen is when each execution's stop was first found due, and last holds
	// those repeated since nothing is held for them any more.
	seen, last sync.Map
}

// Due reports that r's visit passed its deadline with a stop begun that has not
// finished, which the owner's sweep then repeats whoever began it: on each sweep
// for as long as what the stop needs may be held, and once more after that, to
// end it without the helper. now is time.Now, whose differences, like the
// helper's clock, leave out time the computer slept.
func (s *LateStops) Due(r Record, now time.Time) bool {
	if r.Active == nil || r.PendingOperation == "" || r.CancelOperation != "" || r.Active.Launch.Task != "" ||
		!deadline.At(r.Active.Launch.Deadline).Passed(now) {
		return false
	}
	first, _ := s.seen.LoadOrStore(r.ID, now)
	if now.Sub(first.(time.Time)) < SaveGrace+saveSettle {
		return true
	}
	_, tried := s.last.LoadOrStore(r.ID, struct{}{})
	return !tried
}

// sandboxEndedText tells the person what a visit whose sandbox ended before its work
// was saved leaves them.
const sandboxEndedText = "The sandbox ended before its work was saved. Work since the session's last save is lost; " +
	"resume continues from that save."

// Unsaved is the exit of a visit whose checkpoint helper ended before its work
// was saved: a failed exit that says so, with no cause, which older executors
// and homes read too. e is the exit its harness reported, if any.
func (e *Exit) Unsaved() *Exit {
	lost := Exit{Code: 1, Output: sandboxEndedText, Lost: LostAll}
	if e != nil && e.Code != 0 {
		lost.Code = e.Code
	}
	return &lost
}

// Kept records on the exit of l's visit, an interactive session's, what the
// session lost, however the visit ended. open is what its supervisor reported of
// the conversation that was open. The caller saves it with what it kept, once.
func (e *Exit) Kept(l Launch, k Kept, open harness.NativeOpen) {
	if e == nil || l.Task != "" {
		return
	}
	switch {
	case k == KeptInput || k == KeptWorkspace:
		e.Lost = LostAll
	case open == harness.NativeOpenNone:
		// There was none to lose, and its files are saved.
		e.Lost = ""
	case k == KeptFiles || k == KeptCapture && open == harness.NativeOpenUnknown:
		e.Lost = LostConversation
	}
}

// MaxRaisedCheckpointBytes is the highest checkpoint limit that a person can
// set on both a machine and a cluster, which sessions that move need.
const MaxRaisedCheckpointBytes int64 = 64 << 20

// Remedies are what a stop says it waits for when a person can still make the
// work fit in a checkpoint: raise the limit, or make room for its capture.
type Remedies struct{ Limit, Room string }

// HoldUntilItSaves decides, after a visit's turn ended and before its harness is
// ended, whether the stop waits so that a person can act on one of r first. It
// goes on for work that fits, and for work that nothing saves: the harness ends,
// its capture is refused and the stop keeps what StopKeeps says. A task has
// nobody to act, and a check that fails or takes longer than
// harness.NativeCheckWait decides nothing.
func HoldUntilItSaves(ctx context.Context, l Launch, r Remedies, check func(context.Context) (checkpoint.Fit, error)) error {
	if l.Task != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, harness.NativeCheckWait)
	defer cancel()
	switch fit, err := check(ctx); {
	case err == nil && fit == checkpoint.FitOverLimit:
		return &harness.NativeTurnPending{Waiting: r.Limit}
	case err == nil && fit == checkpoint.FitNoRoom:
		return &harness.NativeTurnPending{Waiting: r.Room}
	}
	return nil
}

// unsavedText is the output of an exit whose harness ended as a stop asked,
// for the older clients that don't know Exit.Lost.
const unsavedText = "The conversation could not be saved: it is too large, its files are damaged or its volume is full."

// LostText is what the visit lost since the session's last save, as every
// command says it, or "".
func (e *Exit) LostText() string {
	switch {
	case e == nil:
	case e.Lost == LostConversation:
		return "its conversation since the last save: it could not be found, read or saved. Its files are saved"
	case e.Lost == LostAll:
		return "its work since the last save, which could not be saved"
	}
	return ""
}

// CouldNotSave records that a capture of the visit was refused; Kept then says
// whether its files were saved. A graceful stop has no exit, and gets one that
// failed, as no client may take the visit for one that was kept.
func (e *Exit) CouldNotSave() *Exit {
	if e == nil {
		return &Exit{Code: 1, Output: unsavedText, Lost: LostAll}
	}
	lost := *e
	lost.Lost = LostAll
	return &lost
}

// Stopped reports an exit that only says what a stop could not save: the
// harness ended because the stop asked it to.
func (e *Exit) Stopped() bool {
	return e != nil && e.Cause == "" && e.Lost != "" && e.Output == unsavedText
}
