package session

import (
	"context"
	"errors"
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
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

// Kept is what a stopped visit leaves its session (ADR 0083).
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
	// KeptFiles is what a visit its deadline stopped leaves when its
	// conversation cannot be kept or it had none: the workspace as it was on
	// disk, with the conversation it started from, if any (ADR 0101).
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
	// Deadline is an exited visit of a session that its deadline stopped, as
	// the placement's own clock confirms (Exit.AtDeadline).
	Deadline bool
}

// StopKeeps decides what a stopped visit keeps, the same way for every
// placement. keep is what the stop keeps before any capture. When keep is
// KeptCapture, onCaptureFailure is what the stop keeps instead if the
// captured state does not validate (FallsBack), or zero when every capture
// failure fails the stop, so its retry captures again.
//
// A graceful stop proved its turn complete, so it captures, and a capture
// failure is the stop's failure. A harness that exited proved nothing by
// stopping: its visit is captured only when its own state proves completion
// and it had a conversation, and even then a captured state that does not
// validate keeps what the visit started from rather than failing the stop for
// ever. The capture helper reports such a refusal, such as of a turn the
// harness left unfinished, with its own exit code, which each placement maps
// onto ErrUncapturable.
//
// A visit its deadline stopped is captured whatever its harness, and its last
// turn may lack an end. When its conversation does not validate, it keeps its
// files all the same.
func StopKeeps(e VisitEnd) (keep, onCaptureFailure Kept) {
	start := KeptInput
	if e.First {
		start = KeptWorkspace
	}
	switch {
	case e.Exited && e.Deadline && e.Conversation:
		return KeptCapture, KeptFiles
	case e.Exited && e.Deadline:
		return KeptFiles, start
	case e.Turnless:
		return start, 0
	case e.Exited && (!e.ProvesCompletion || !e.Conversation):
		return start, 0
	case e.Exited:
		return KeptCapture, start
	}
	return KeptCapture, 0
}

// Keep captures what a fenced visit keeps, by StopKeeps and FallsBack, and
// returns it. capture is called with KeptCapture or KeptFiles; what is left is
// what the visit started from, which needs no capture. discarded hears of each
// capture the stop gives up for next.
func Keep(ctx context.Context, e VisitEnd, capture func(Kept) error, discarded func(next Kept, err error)) (Kept, error) {
	for {
		keep, next := StopKeeps(e)
		if keep != KeptCapture && keep != KeptFiles {
			return keep, nil
		}
		err := capture(keep)
		if err == nil {
			return keep, nil
		}
		if !FallsBack(ctx, err, next) {
			return 0, err
		}
		discarded(next, err)
		if next != KeptFiles {
			return next, nil
		}
		e.Conversation = false
	}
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

// SaveGrace is how long after its deadline an interactive session's checkpoint
// helper, and on a cluster its sandbox, is kept so its work can be saved (ADR
// 0100, ADR 0101). The helper, every placement and the cluster's controller use
// it. It is counted from the deadline, so nothing restarts or extends it.
const SaveGrace = 5 * time.Minute

// SaveBy is when the checkpoint helper of a visit with that deadline ends by
// itself: never without one, SaveGrace after an interactive session's, and at a
// task's own deadline.
func SaveBy(until time.Time, task string) deadline.Deadline {
	if until.IsZero() || task != "" {
		return deadline.At(until)
	}
	return deadline.At(until.Add(SaveGrace))
}

// saveSettle is how long after SaveBy the helper is certain to be seen ended,
// so that a stop finishes without it.
const saveSettle = 30 * time.Second

// StopDue reports that r's visit passed its deadline with a stop begun that has
// not finished, which the owner's sweep then repeats whoever began it. While
// held, what the stop needs is still kept and each sweep repeats it; after that
// one more attempt ends it without the helper.
func (r Record) StopDue(now time.Time) (due, held bool) {
	if r.Active == nil || r.PendingOperation == "" || r.CancelOperation != "" || r.Active.Launch.Task != "" ||
		!deadline.At(r.Active.Launch.Deadline).Passed(now) {
		return false, false
	}
	return true, !SaveBy(r.Active.Launch.Deadline, "").Passed(now.Add(-saveSettle))
}

// unsavedText tells the person what a visit whose sandbox ended before its work
// was saved leaves them.
const unsavedText = "The sandbox ended before its work was saved. Work since the session's last save is lost; " +
	"resume continues from that save."

// Unsaved is the exit of a visit whose checkpoint helper ended before its work
// was saved: a failed exit that says so, with no cause, which older executors
// and homes read too. e is the exit its harness reported, if any.
func (e *Exit) Unsaved() *Exit {
	lost := Exit{Code: 1, Output: unsavedText}
	if e != nil && e.Code != 0 {
		lost.Code = e.Code
	}
	return &lost
}

// deadlineSkew is how far the clock of the machine that ran a visit may be
// ahead of the placement's when it says the deadline passed.
const deadlineSkew = time.Minute

// AtDeadline reports that the deadline of l, an interactive session's launch,
// stopped its harness. The harness's own report alone never proves it: the
// placement's clock, now, must agree.
func (e *Exit) AtDeadline(l Launch, now time.Time) bool {
	return e != nil && e.Deadline && l.Task == "" && deadline.At(l.Deadline).Passed(now.Add(deadlineSkew))
}

// Kept records on the exit of l's visit, an interactive session's, what the
// session lost, however the visit ended. none: the visit is known to have had no
// conversation, so there was none to lose, nor work of an agent's. The caller
// saves it with what it kept. An Unsaved exit says so already.
func (e *Exit) Kept(l Launch, k Kept, none bool) {
	if e == nil || l.Task != "" || e.Output == unsavedText {
		return
	}
	e.Lost = ""
	switch {
	case none:
	case k == KeptFiles:
		e.Lost = LostConversation
	case k == KeptInput || k == KeptWorkspace:
		e.Lost = LostAll
	}
}
