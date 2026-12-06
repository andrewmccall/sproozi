package session

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// boundLaunch is source as a first visit whose launch is one of the sizes a
// journal keeps: one capability, the most capabilities with long names, or
// the most harness arguments of half or all the bytes each may have.
func boundLaunch(source Launch, size string) Launch {
	first := source
	first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	switch size {
	case "32 capabilities":
		first.Allowances = cloneAllowances(source.Allowances)
		for i := len(first.Allowances); i < 32; i++ {
			first.Allowances[fmt.Sprintf("%s-%02d", strings.Repeat("c", 120), i)] = source.Allowances[testCapability]
		}
	case "large arguments", "maximal arguments":
		bytes := 4096
		if size == "large arguments" {
			bytes = 2048
		}
		first.HarnessArgs = make([]string, 64)
		for i := range first.HarnessArgs {
			first.HarnessArgs[i] = "--x=" + strings.Repeat("a", bytes-len("--x="))
		}
	}
	return first
}

// forkJournal copies the coordinator directory dir, without its owner lock,
// and opens it with copies of the placements, so each fork goes on from the
// same journal and placement state.
func forkJournal(t *testing.T, dir string, local, remote *fakePlacement) (*Coordinator, *fakePlacement, *fakePlacement) {
	t.Helper()
	fork := filepath.Join(testutil.PrivateDir(t), "journal")
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() == "owner.lock" {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return testutil.MkdirAll(filepath.Join(fork, rel), 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return testutil.WriteFile(filepath.Join(fork, rel), data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	forkLocal, forkRemote := *local, *remote
	forkLocal.records, forkRemote.records = maps.Clone(local.records), maps.Clone(remote.records)
	c, err := Open(fork, map[string]Placement{testLocal: &forkLocal, testRemote: &forkRemote}, testMaxCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, &forkLocal, &forkRemote
}

// The journal's bounds refuse an operation that starts work, a first visit
// or a move, before it records anything, while room remains for everything
// that can follow it. So from the first refusal a stop, a cancellation and
// a recovery each still commit, for launches of every size: no execution
// strands in a phase that no command settles.
func TestJournalBoundLeavesRoomToEndEveryExecution(t *testing.T) {
	t.Parallel()
	for _, size := range []string{"one capability", "32 capabilities", "large arguments", "maximal arguments"} {
		t.Run(size, func(t *testing.T) {
			if raceDetector && (size == "one capability" || size == "32 capabilities") {
				// Their 410 and 37 moves each write a journal of up to
				// 1 MiB; the argument sizes reach the bound in two moves and
				// prove the same property through the same code.
				t.Skip("too slow under the race detector")
			}
			t.Parallel()
			c, dir, local, remote, start := setup(t)
			local.charge, remote.charge = budget.TrustedUsage{}, budget.TrustedUsage{}
			first := boundLaunch(start.Source, size)
			id := first.ExecutionID
			if _, err := c.Create(first, start.Input, ""); err != nil {
				t.Logf("first visit refused: %v", err)
				// A first visit too large to end is refused before anything
				// is retained.
				if _, missing := c.Inspect(id); !errors.Is(err, ErrJournalFull) || !os.IsNotExist(missing) {
					t.Fatalf("refused first visit: %v, retained: %v", err, missing)
				}
				return
			}
			if r, err := c.Recover(t.Context(), id); err != nil || r.Phase != PhaseActive {
				t.Fatalf("first visit: %s %v", r.Phase, err)
			}
			var err error
			moves := 0
			for destinations := []string{testRemote, testLocal}; err == nil; moves++ {
				_, err = c.Move(t.Context(), id, uuid.NewString(), destinations[moves%2])
			}
			r, inspectErr := c.Inspect(id)
			if !errors.Is(err, ErrJournalFull) || inspectErr != nil || r.Phase != PhaseActive || r.PendingOperation != "" {
				t.Fatalf("move %d: %v, left %s: %v", moves, err, r.Phase, inspectErr)
			}
			t.Logf("move %d refused: %v", moves, err)
			for _, end := range []string{"a stop", "a cancellation", "a recovery"} {
				endFromBound(t, end, dir, local, remote, id)
			}
			movePastBound(t, c, id, moves)
		})
	}
}

// endFromBound forks the journal in dir, whose move the bound refused, and
// checks that end, a stop, a cancellation or a recovery, settles it.
func endFromBound(t *testing.T, end, dir string, local, remote *fakePlacement, id string) {
	t.Helper()
	c, local, remote := forkJournal(t, dir, local, remote)
	var r Record
	var err error
	switch end {
	case "a stop":
		r, err = c.Finalize(t.Context(), id, uuid.NewString())
	case "a cancellation":
		local.abortSealed, remote.abortSealed = true, true
		r, err = c.Cancel(t.Context(), id, uuid.NewString(), nil)
	case "a recovery":
		// The stop does not prove the writer stopped; recover finishes it.
		local.unknownStop, remote.unknownStop = true, true
		if r, err = c.Finalize(t.Context(), id, uuid.NewString()); r.Phase != PhaseUnknownStop {
			t.Fatalf("unproven stop: %s %v", r.Phase, err)
		}
		local.unknownStop, remote.unknownStop = false, false
		r, err = c.Recover(t.Context(), id)
	}
	stored, inspectErr := c.Inspect(id)
	if err != nil || inspectErr != nil || !stored.Phase.Settled() {
		t.Fatalf("%s at the bound: %s %v; stored %s %v", end, r.Phase, err, stored.Phase, inspectErr)
	}
}

// movePastBound goes on moving the execution c keeps past the bound's
// refusal, as an earlier release did, until a move's write exceeds the
// bound. Which write that is depends on the record's exact size. When it is
// the destination's launch, the execution is left preparing with no launch:
// stop and recover fail the same write, and cancel ends it. Any other phase
// it is left in needs a write that does not fit, and no command ends it.
func movePastBound(t *testing.T, c *Coordinator, id string, moves int) {
	t.Helper()
	var err error
	for ; err == nil; moves++ {
		_, err = moveWithoutRoom(t, c, id, []string{testRemote, testLocal}[moves%2])
	}
	r, inspectErr := c.Inspect(id)
	if inspectErr != nil {
		t.Fatal(inspectErr)
	}
	if r.Phase != PhasePreparing || r.Operations[len(r.Operations)-1].Launch != nil {
		t.Logf("an earlier release's move %d left %s, which no command ends: %v", moves, r.Phase, err)
		return
	}
	if _, err = c.Finalize(t.Context(), id, uuid.NewString()); err == nil {
		t.Fatal("a stop of a move past the bound succeeded")
	}
	if _, err = c.Recover(t.Context(), id); err == nil {
		t.Fatal("a recovery of a move past the bound succeeded")
	}
	if r, err = c.Cancel(t.Context(), id, uuid.NewString(), nil); err != nil || r.Phase != PhaseCancelled {
		t.Fatalf("cancel of a move past the bound: %s %v", r.Phase, err)
	}
}

// moveWithoutRoom is Move as releases before the journal's reserve made it,
// recording intent without checking room for what follows.
func moveWithoutRoom(t *testing.T, c *Coordinator, id, destination string) (Record, error) {
	t.Helper()
	r, err := c.load(id)
	if err != nil {
		return r, err
	}
	stage := stagePrepare
	if r.Active != nil {
		stage = stageStop
	}
	op := uuid.NewString()
	r.Operations = append(r.Operations, Operation{ID: op, Destination: destination, Stage: stage})
	r.PendingOperation = op
	if err = c.commit(&r, evMove); err != nil {
		return r, err
	}
	return c.drive(t.Context(), r, len(r.Operations)-1)
}

// The argument totals docs/reference/session-commands.md states: with one
// allowance, a first visit whose harness arguments total 240 KiB starts and
// stops, and one whose arguments total 128 KiB can also move once. The
// largest measured were 253777 and 141008 bytes.
const documentedStartArgs, documentedMoveArgs = 240 << 10, 128 << 10

// argsTotalling is harness arguments of the most bytes each that total
// bytes, in characters JSON does not escape.
func argsTotalling(bytes int) []string {
	var args []string
	for bytes > 0 {
		n := min(bytes, 4096)
		args = append(args, strings.Repeat("a", n))
		bytes -= n
	}
	return args
}

// The argument totals the reference states still start, move and stop, so
// the journal's reserve cannot shrink them silently.
func TestDocumentedArgumentTotalsStartAndMove(t *testing.T) {
	t.Parallel()
	c, _, _, _, start := setup(t)
	for _, tc := range []struct {
		bytes int
		move  bool
	}{{documentedStartArgs, false}, {documentedMoveArgs, true}} {
		first := start.Source
		first.ExecutionID, first.OperationID, first.AllocationID = uuid.NewString(), uuid.NewString(), uuid.NewString()
		first.HarnessArgs = argsTotalling(tc.bytes)
		if _, err := c.Create(first, start.Input, ""); err != nil {
			t.Fatalf("first visit with %d bytes of arguments: %v", tc.bytes, err)
		}
		if _, err := c.Recover(t.Context(), first.ExecutionID); err != nil {
			t.Fatal(err)
		}
		if tc.move {
			if _, err := c.Move(t.Context(), first.ExecutionID, uuid.NewString(), testRemote); err != nil {
				t.Fatalf("move with %d bytes of arguments: %v", tc.bytes, err)
			}
		}
		if r, err := c.Finalize(t.Context(), first.ExecutionID, uuid.NewString()); err != nil || r.Phase != PhaseIdle {
			t.Fatalf("stop with %d bytes of arguments: %s %v", tc.bytes, r.Phase, err)
		}
	}
}
