package session

import (
	"errors"
	"sync"
	"time"
)

// ErrStartPending reports a start that still waits for its sandbox, which can
// still come: nothing is wrong with it and the journal holds it as it was, so
// its owner repeats the same request until the sandbox runs, the placement
// refuses the start or someone ends it (ADR 0105). StartPending says why it
// waits.
var ErrStartPending = errors.New("session: the start still waits for its sandbox")

// StartPending is ErrStartPending with why the start waits, in plain text.
type StartPending struct{ Reason string }

func (e *StartPending) Error() string {
	if e.Reason == "" {
		return ErrStartPending.Error()
	}
	return ErrStartPending.Error() + ": " + e.Reason
}

func (e *StartPending) Is(target error) bool { return target == ErrStartPending }

// startPatience is how long an owner repeats a start that was seen to wait
// while its attempts fail, such as during a restart of the cluster's API
// server or of the executor.
const startPatience = 2 * time.Minute

// attemptFailed is why a start waits while its attempts fail.
const attemptFailed = "the last attempt to continue it failed; it is tried again"

// WaitingStarts is what one owner's process remembers of the starts it
// repeats, by session.
type WaitingStarts struct{ starts sync.Map }

type waitingStart struct {
	reason string
	// failing is when its attempts began to fail, or zero.
	failing time.Time
}

// CarryOn reports whether the owner repeats session id's start after an
// attempt that ended with err: it does while the start waits, and, once it
// was seen to wait, through startPatience of attempts whose outcome is
// unknown. unknown says that err is such a failure, rather than an answer.
func (w *WaitingStarts) CarryOn(id string, err error, unknown bool, now time.Time) bool {
	if pending, ok := errors.AsType[*StartPending](err); ok {
		w.starts.Store(id, waitingStart{reason: pending.Reason})
		return true
	}
	seen, waits := w.starts.Load(id)
	if !waits {
		return false
	}
	start := seen.(waitingStart)
	if start.failing.IsZero() {
		start.failing = now
	}
	if err == nil || !unknown || now.Sub(start.failing) >= startPatience {
		w.starts.Delete(id)
		return false
	}
	start.reason = attemptFailed
	w.starts.Store(id, start)
	return true
}

// Reason is why session id's start waits, or "" when it does not.
func (w *WaitingStarts) Reason(id string) string {
	if seen, ok := w.starts.Load(id); ok {
		return seen.(waitingStart).reason
	}
	return ""
}

// Forget ends what is remembered of session id's start.
func (w *WaitingStarts) Forget(id string) { w.starts.Delete(id) }
