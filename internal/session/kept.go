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

// FallsBack reports whether a stop whose capture failed with err keeps
// onCaptureFailure, as StopKeeps returned it, instead of failing. Only a
// failure of the captured state itself does, and only while the stop's
// context has not ended: a capture cut off by the stop's bound or an abort,
// a helper or exec failure and a storage failure all fail the stop, so its
// retry captures again.
func FallsBack(ctx context.Context, err error, onCaptureFailure Kept) bool {
	return onCaptureFailure != 0 && ctx.Err() == nil && errors.Is(err, checkpoint.ErrStateRefused)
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
)

// VisitEnd is what a placement knows, once a visit's writer is fenced, about
// how the visit ended.
type VisitEnd struct {
	// First is a first visit, started from a workspace rather than a
	// checkpoint.
	First bool
	// Turnless is a visit whose stop reported no conversation (ADR 0032).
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
// An interactive visit is captured however it ended: the writer is fenced, every
// conversation is saved as it is on disk, and a last turn without an end is kept as
// interrupted, never as completed (ADR 0101, ADR 0103). Only a workspace that can't
// be saved refuses it.
//
// A task must prove its result. A graceful stop proved its turn complete, so it
// captures. A harness that exited proved nothing by stopping: a task's visit is then
// captured only when its own state proves completion and it had a conversation, and
// even then a captured state that does not validate keeps what the visit started from
// rather than failing the stop for ever. The exit says what is lost
// (Exit.CouldNotSave).
func StopKeeps(e VisitEnd) (keep, onCaptureFailure Kept) {
	start := e.start()
	if !e.Interactive && (e.Turnless || e.Exited && (!e.ProvesCompletion || !e.Conversation)) {
		return start, 0
	}
	return KeptCapture, start
}

// Keep captures what a fenced visit keeps, by StopKeeps and FallsBack, and
// returns it. discarded hears of a capture the stop gives up for next, which is what
// the visit started from.
func Keep(ctx context.Context, e VisitEnd, capture func() error, discarded func(next Kept, err error)) (Kept, error) {
	keep, next := StopKeeps(e)
	if keep != KeptCapture {
		return keep, nil
	}
	err := capture()
	if err == nil {
		return keep, nil
	}
	if errors.Is(err, checkpoint.ErrOlderHelper) && !e.Exited && !e.Turnless {
		// As under that release, the stop fails with its files still there, and can be
		// repeated or cancelled.
		return 0, err
	}
	if !FallsBack(ctx, err, next) {
		return 0, err
	}
	discarded(next, err)
	return next, nil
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
		return "conversations and files"
	case KeptInput:
		return "checkpoint it started from"
	case KeptWorkspace:
		return "workspace it started from"
	}
	return "nothing"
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

// helperEndedText tells the person what a visit whose save helper ended before it saved
// the work leaves them. The sandbox's agent may have run on, so it names the helper.
const helperEndedText = "The helper that saves the session's work ended before it saved it. Work since the " +
	"session's last save is lost; resume continues from that save."

// Unsaved is the exit of a visit whose checkpoint helper ended before its work
// was saved: a failed exit that says so, with no cause, which older executors
// and homes read too. e is the exit its harness reported, if any.
func (e *Exit) Unsaved() *Exit {
	lost := Exit{Code: 1, Output: helperEndedText, Lost: LostAll}
	if e != nil && e.Code != 0 {
		lost.Code = e.Code
	}
	return &lost
}

// Kept is the exit of l's visit, an interactive session's, with what the session
// lost, however the visit ended. open is what its supervisor reported of the
// conversation that was open, and saved is what a resume opens, when k is a capture.
// A graceful stop has no exit, and gets one when that conversation can't be opened.
// The caller saves it with what it kept, once.
func (e *Exit) Kept(l Launch, k Kept, open harness.NativeOpen, saved checkpoint.Saved) *Exit {
	unopened := saved.Summary.Unopened != nil
	if l.Task != "" {
		return e
	}
	if e == nil {
		if !unopened {
			return nil
		}
		return &Exit{Code: 1, Output: unopenedText, Lost: LostConversation}
	}
	kept := *e
	switch {
	case k != KeptCapture:
		kept.Lost = LostAll
	case unopened, open == harness.NativeOpenUnknown && saved.OnlyOpen:
		// An earlier release's helper can't look for the one that was open.
		kept.Lost = LostConversation
	default:
		// It is saved, or there was none.
		kept.Lost = ""
	}
	return &kept
}

// The output of an exit whose harness ended as a stop asked, for the older clients
// that don't know Exit.Lost.
const (
	unsavedText  = "The session could not be saved: its workspace is too large or can't be read."
	unopenedText = "The chat that was open can't be opened again. The session's files and its other chats are saved."
)

// CouldNotSave records that a capture of the visit was refused. A graceful stop has
// no exit, and gets one that failed, as no client may take the visit for one that
// was kept.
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
	return e != nil && e.Cause == "" && e.Lost != "" && (e.Output == unsavedText || e.Output == unopenedText)
}
