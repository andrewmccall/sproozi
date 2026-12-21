package checkpoint

import (
	"errors"
	"fmt"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// The checkpoint helper's capture commands end with one of these codes
// when it fails, so the placement that runs it can tell a stopped state it
// refused from a capture it could not carry out (ADR 0083). They are a
// contract between the helper and the placements, which both import them.
// They differ from 1, which every failure of a helper older than the codes
// returns and every other command still returns, from a shell's 126 and 127,
// and from a signal's 128+n; they follow sysexits(3).
const (
	// ExitStateRefused (EX_DATAERR): the stopped state can't be saved, a property
	// of the fenced bytes that capturing again finds the same: a workspace over
	// the bound, or a task's conversation that proves no result
	// (harness.ErrStateRefused).
	ExitStateRefused = 65
	// ExitTryAgain (EX_TEMPFAIL): a part of the save failed, and the helper noted it.
	// The next capture repeats it, or leaves out a part that failed twice.
	ExitTryAgain = 75
	// ExitCaptureFailed (EX_IOERR): the capture could not be carried out, such as
	// when its output could not be written. Repeating it may succeed.
	ExitCaptureFailed = 74
	// ExitPrepareFailed (EX_CANTCREAT): the saved session could not be restored. An
	// older helper, which can't read this release's, ends with 1.
	ExitPrepareFailed = 73
	// ExitNothingToTakeOver (EX_NOINPUT): a helper that replaced one which ended
	// found no restored pair on the volume. A Docker volume is memory, which ends
	// with the last container that mounts it, so its work is gone.
	ExitNothingToTakeOver = 66
)

// HelperFailurePrefix starts the line every release of the helper writes to
// its standard error before it exits with a failure, since the helper
// existed. A Docker exec's own failures, such as "Cannot connect to the Docker
// daemon" or "Error response from daemon", also exit 1 but never carry it, so
// the Docker placement tells an older helper's code 1 from the CLI's by it.
const HelperFailurePrefix = "Checkpoint operation failed:"

// ErrStateRefused marks a refusal of the stopped state (ExitStateRefused).
var ErrStateRefused = harness.ErrStateRefused

// ErrTryAgain marks a failure that the helper noted for the next capture.
var ErrTryAgain = errors.New("checkpoint: to be captured again")

// RefuseState marks err as a refusal of the stopped state; nil stays nil.
func RefuseState(err error) error {
	if err == nil || errors.Is(err, ErrStateRefused) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStateRefused, err)
}

// CaptureExitCode is the code a capture command ends with for err: 0, or which
// of the failures it is.
func CaptureExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrStateRefused):
		return ExitStateRefused
	case errors.Is(err, ErrTryAgain):
		return ExitTryAgain
	}
	return ExitCaptureFailed
}

// exitKilled is the code of a command that SIGKILL ended, as the kernel does
// when the helper's container runs out of memory.
const exitKilled = 137

// HelperExitCode is the exit code of a helper command that failed with err, as
// the exec reports it, and false when err carries none: a transport or exec
// failure, or a command that never ended. A Docker exec reports it through
// ExitCode, a Kubernetes exec through ExitStatus; a command a signal ended
// reports a negative code or 128+n.
func HelperExitCode(err error) (int, bool) {
	var docker interface{ ExitCode() int }
	if errors.As(err, &docker) {
		return docker.ExitCode(), true
	}
	var kube interface{ ExitStatus() int }
	if errors.As(err, &kube) {
		return kube.ExitStatus(), true
	}
	return 0, false
}
