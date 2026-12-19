package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// ErrJournalFull refuses an operation that starts work, a first visit or a
// move, before it records anything, because the execution's journal could
// not then also keep everything that can follow it. Stop, cancel and recover
// are never refused for room: it was kept for them when their visit started
// (ADR 0058).
var ErrJournalFull = errors.New("session: the execution's journal has no room for another visit")

// errMoveRoom is ErrJournalFull for a move, which leaves the execution as it
// was, so it can be stopped and continued by a new execution.
var errMoveRoom = fmt.Errorf("%w; run \"sproozi stop\" and then \"sproozi resume\" for the session, "+
	"which continues it in a new execution with its own journal", ErrJournalFull)

// errFirstVisitRoom is ErrJournalFull for a first visit, which is retained
// with nothing.
var errFirstVisitRoom = fmt.Errorf("%w; start it with fewer or shorter harness arguments", ErrJournalFull)

// journalSlack covers what the steps after a start change in place rather
// than append: the committed checkpoint and thread, the phase, the epoch,
// the pending operation and the digits of the remaining allowance. A record
// with a checkpoint changes them by a few hundred bytes.
const journalSlack = 4096

// roomToStart reports whether r, whose last operation starts a visit from
// its launch, can keep every write that may follow, at the largest each can
// be: a running source's stop, the destination's preparation and
// activation, and then its stop and a cancellation, each visit ended with a
// receipt for every capability and the largest exit report. A record that
// passes therefore lets stop, cancel and recover commit, whatever the
// placements report.
func roomToStart(r Record) error {
	last := r.Operations[len(r.Operations)-1]
	if len(r.Operations) >= maxOperations {
		// The visit's own stop needs one more operation.
		return ErrJournalFull
	}
	end := r
	end.Operations = slices.Clone(r.Operations)
	end.Visits = slices.Clone(r.Visits)
	if r.Active != nil {
		end.Visits = append(end.Visits, endedVisit(r.Active.Launch))
		end.Active = nil
	}
	incarnation := largestIncarnation()
	end.Operations[len(end.Operations)-1].Incarnation = &incarnation
	end.Operations = append(end.Operations, Operation{ID: last.ID, Finalize: true, Stage: stageComplete})
	end.Visits = append(end.Visits, endedVisit(*last.Launch))
	end.CancelOperation = last.ID
	data, err := json.Marshal(end)
	if err != nil {
		return err
	}
	if int64(len(data))+journalSlack > maxJournalBytes {
		return ErrJournalFull
	}
	return nil
}

// endedVisit is the largest visit a launch can leave once its writer
// stopped: a receipt that repeats the launch, usage of the most digits for
// every capability, and an exit report whose output JSON escapes every byte.
func endedVisit(l Launch) Visit {
	incarnation := largestIncarnation()
	usage := make(map[string]budget.TrustedUsage, len(l.Allowances))
	for name := range l.Allowances {
		usage[name] = budget.TrustedUsage{Units: math.MinInt64, CostMicros: math.MinInt64}
	}
	return Visit{
		Exit: &Exit{Code: math.MinInt, Output: strings.Repeat("<", ExitOutputMax), Deadline: true,
			Cause: harness.NativeExitTerminated, Lost: LostAll},
		CheckpointDigest: "sha256:" + strings.Repeat("0", 64), ActualStopped: true,
		Launch: l, Incarnation: incarnation, Receipt: &Receipt{Launch: l, Incarnation: incarnation, Usage: usage},
	}
}

// largestIncarnation names resources with the longest names a placement may
// report.
func largestIncarnation() Incarnation {
	return Incarnation{ExecutionID: strings.Repeat("x", 128), ResourceUID: strings.Repeat("x", 128)}
}
