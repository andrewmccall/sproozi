package work

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
)

func decodeInput(b []byte, v any) error {
	if err := decode(b, v); err != nil {
		return &profile.Rejection{Code: profile.CodeInvalid}
	}
	return nil
}

// OutcomeCode maps an owner error to its public code. Only semantic rejections
// keep their own code; everything else is unavailable.
func OutcomeCode(err error) profile.Code {
	if rejection, ok := errors.AsType[*profile.Rejection](err); ok {
		return rejection.Code
	}
	if remote, ok := errors.AsType[*profile.RemoteError](err); ok {
		return remote.Code
	}
	// Filesystem, transport and backend errors carry private details and do not
	// establish a semantic rejection, absent execution or known usage.
	return profile.CodeUnavailable
}

// UnknownOutcome reports a failure of an owner's step that says nothing of what
// was asked, such as an API server or executor that did not answer.
func UnknownOutcome(err error) bool {
	if err == nil || OutcomeCode(err) != profile.CodeUnavailable {
		return false
	}
	return !slices.ContainsFunc([]error{context.Canceled, session.ErrStartEnded, session.ErrStartRefused, session.ErrEndUnproven,
		session.ErrRecordContradicted, session.ErrSessionCancelled, session.ErrCancellationUnfinished, session.ErrRecoveryRequired,
		session.ErrStopPending}, func(answer error) bool { return errors.Is(err, answer) })
}

func outcomeStatus(code profile.Code) int {
	switch code {
	case profile.CodeInvalid:
		return http.StatusBadRequest
	case profile.CodeDenied:
		return http.StatusForbidden
	case profile.CodeConflict, profile.CodeDialogOpen:
		return http.StatusConflict
	case profile.CodeExpired:
		return http.StatusGone
	case profile.CodeUnsupported:
		return http.StatusUnprocessableEntity
	case profile.CodeSessionsFull, profile.CodeRetentionFull, profile.CodeExecutionsFull, profile.CodeOperationsFull:
		return http.StatusInsufficientStorage
	default:
		return http.StatusServiceUnavailable
	}
}

func outcomeMessage(err error) string {
	code := OutcomeCode(err)
	return fmt.Sprintf("%s: %s", code, profile.OwnerOutcomeMessage(code))
}
