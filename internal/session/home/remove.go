package home

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session"
)

// Remove deletes a stopped or cancelled session: its catalogue entry, its
// executions' journals and the retained workspaces, checkpoints and profiles
// nothing else uses. It refuses a session that still has a writer, an
// operation in progress or unsettled usage (nextSteps), and removes an
// unfinished pull only once its source refuses the claim
// (removeUnfinishedPull).
// Accounting and grant records are kept. Executions of the session that its
// entry never recorded are released first (releaseOrphans), so none outlives
// the session.
//
// A damaged session goes the way of removeDamaged.
func (s *Service) Remove(ctx context.Context, id string) (Status, error) {
	unlock, err := s.lockSession(id)
	if err != nil {
		return Status{}, err
	}
	defer unlock()
	status, err := s.Status(id)
	if err != nil {
		return Status{}, err
	}
	status.Session = nil
	if status.Problem != "" {
		return status, s.removeDamaged(ctx, id, status)
	}
	catalogued := false
	var executions []string
	var c *localSession
	r, err := s.readCatalog(id)
	switch {
	case err == nil && !r.Claimed:
		if err = s.removeUnfinishedPull(ctx, &r); err != nil {
			return Status{}, err
		}
		s.reclaim()
		return status, nil
	case err == nil:
		st, _, stateErr := s.sessionState(r)
		if stateErr != nil {
			return Status{}, stateErr
		}
		if err = refusal(id, st, ActionRemove); err != nil {
			return Status{}, err
		}
		if err = s.releaseOrphans(ctx, r); err != nil {
			return Status{}, err
		}
		catalogued, c = true, &r
		executions = r.allExecutions()
	case os.IsNotExist(err):
		execution, inspectErr := s.coordinator.Inspect(id)
		if inspectErr != nil {
			return Status{}, inspectErr
		}
		if execution.Session != "" {
			unlockOwner, recorded, ownerErr := s.lockUnrecorded(execution)
			if ownerErr != nil {
				return Status{}, ownerErr
			}
			defer unlockOwner()
			if recorded {
				return Status{}, rejectedError(fmt.Sprintf("home: %s belongs to session %s; remove that session", id,
					execution.Session))
			}
			if !session.Removable(execution) {
				return Status{}, unrecordedProblem(execution.Session, id)
			}
		}
		executions = []string{id}
	default:
		return Status{}, err
	}
	for _, execution := range executions {
		record, inspectErr := s.coordinator.Inspect(execution)
		if os.IsNotExist(inspectErr) || errors.Is(inspectErr, session.ErrJournalInvalid) {
			if err = s.endUnusable(ctx, execution); err != nil {
				return Status{}, err
			}
			continue
		}
		if inspectErr != nil {
			journal := filepath.Join(s.config.Directory, journalDirectory, execution+".json")
			return Status{}, s.newDamage(execution, journal, inspectErr, nil, "").refusal()
		}
		if !session.Removable(record) {
			return Status{}, problem(id, derive(c, &record, s.coordinator.PastDeadline))
		}
	}
	if err = s.removeFiles(id, executions, catalogued); err != nil {
		return Status{}, err
	}
	return status, nil
}

// removeFiles deletes the session's entry and its executions' journals, and then
// what nothing else needs.
func (s *Service) removeFiles(id string, executions []string, catalogued bool) error {
	err := s.coordinator.RemoveJournals(executions, func() error {
		if !catalogued {
			return nil
		}
		return s.removeCatalog(id)
	})
	if errors.Is(err, session.ErrNotRemovable) {
		return rejectedError(fmt.Sprintf("home: session %s changed while being removed; "+
			"run \"sproozi status %s\"", id, id))
	}
	if errors.Is(err, session.ErrBusy) {
		return rejectedError("home: another operation is in progress; run the command again shortly")
	}
	if err != nil {
		return err
	}
	s.reclaim()
	return nil
}

// allExecutions lists the session's executions, its current one included.
func (r localSession) allExecutions() []string {
	executions := slices.Clone(r.Executions)
	if r.Current != "" && !slices.Contains(executions, r.Current) {
		executions = append(executions, r.Current)
	}
	return executions
}

// removeDamaged removes a damaged session without reading what it kept, whatever it
// was doing: what may still run of it on this machine is stopped first. Without its
// journal, what it may run on a cluster is unknown and goes on until its deadline.
// The damaged copy of an unfinished pull is only dropped: its cluster keeps the
// session, so another pull can bring it. The caller holds the session's lock.
func (s *Service) removeDamaged(ctx context.Context, id string, status Status) error {
	if status.ID != id {
		return rejectedError(fmt.Sprintf("home: %s belongs to session %s; remove that session", id, status.ID))
	}
	d := s.damageOf(id)
	if d == nil {
		return rejectedError(fmt.Sprintf("home: session %s changed while being removed; run \"sproozi status %s\"", id, id))
	}
	if d.phase != PhaseDamaged {
		return d.refusal()
	}
	r, entryErr := s.readCatalog(id)
	var executions []string
	var err error
	if entryErr == nil {
		executions, err = r.allExecutions(), s.releaseOrphans(ctx, r)
	} else {
		executions, err = s.cancelExecutions(ctx, id)
	}
	if err != nil {
		return err
	}
	for _, execution := range executions {
		if _, err = s.coordinator.Inspect(execution); err != nil {
			if err = s.endUnusable(ctx, execution); err != nil {
				return err
			}
		}
	}
	return s.removeFiles(id, executions, !os.IsNotExist(entryErr))
}

// removeUnfinishedPull removes the entry of a pull its source refused for
// good. Nothing here tells such a pull from one whose claim reply was lost,
// so rm asks the source again with the pull's own claim, which a source
// that recorded it replays. A refusal removes the entry; the caller then
// removes the checkpoint only it named. A granted claim finishes the pull,
// and rm refuses, so removing the session this machine now holds takes a
// second rm. Any other answer leaves the pull unfinished. The caller holds
// the session's lock; an unfinished pull has no executions.
func (s *Service) removeUnfinishedPull(ctx context.Context, r *localSession) error {
	source := s.workSource(r.Source)
	if source == nil {
		return problem(r.ID, state{phase: PhaseImporting})
	}
	err := s.claimPull(ctx, r, source)
	var refused *pullRefusedError
	switch {
	case errors.As(err, &refused):
		return s.removeCatalog(r.ID)
	case err == nil:
		return rejectedError(fmt.Sprintf("home: session %s was not removed: its cluster handed it to this machine, "+
			"which finished pulling it, so it is now retained here; run \"sproozi rm %s\" again to remove it, or "+
			"\"sproozi resume %s\" to continue it", r.ID, r.ID, r.ID))
	}
	return rejectedError(fmt.Sprintf("home: session %s is still being pulled, and its cluster did not say whether it "+
		"hands the session over (%v); finish with \"sproozi pull %s\" first", r.ID, err, r.ID))
}

// lockUnrecorded holds the lock of execution's session, so the session's own
// commands cannot release it meanwhile, and reports whether the session
// records the execution. A session that is gone records nothing.
func (s *Service) lockUnrecorded(execution session.Record) (func(), bool, error) {
	unlock, err := s.lockSession(execution.Session)
	if err != nil {
		return nil, false, err
	}
	owner, err := s.readCatalog(execution.Session)
	switch {
	case os.IsNotExist(err):
		return unlock, false, nil
	case err != nil:
		unlock()
		return nil, false, err
	}
	return unlock, owner.Current == execution.ID || slices.Contains(owner.Executions, execution.ID), nil
}

// removeCatalog deletes a session's catalogue entry.
func (s *Service) removeCatalog(id string) error {
	dir, err := s.catalogDir()
	if err != nil {
		return err
	}
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	if err = os.Remove(filepath.Join(dir, id+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// cancelExecutions stops what runs of session id, whose entry can't be used or which
// is an execution without a session, and returns its executions, as their journals tell.
func (s *Service) cancelExecutions(ctx context.Context, id string) ([]string, error) {
	journals, err := s.coordinator.List()
	if err != nil {
		return nil, err
	}
	// Its first execution has its ID, even if that journal can't be used either.
	executions := []string{id}
	for _, journal := range journals {
		r, err := s.coordinator.Inspect(journal)
		if err != nil || r.ID != id && r.Session != id {
			continue
		}
		if journal != id {
			executions = append(executions, journal)
		}
		if session.Removable(r) {
			continue
		}
		if r, err = s.coordinator.Cancel(ctx, journal, cmp.Or(r.CancelOperation, uuid.NewString()), nil); err != nil {
			return nil, fmt.Errorf("home: stopping execution %s of damaged session %s: %w", journal, id, err)
		}
		if !session.Removable(r) {
			return nil, fmt.Errorf("home: execution %s of damaged session %s is still %s", journal, id, r.Phase)
		}
	}
	return executions, nil
}

// visitEnder is implemented by placements that can end an execution's visits from
// their own records.
type visitEnder interface {
	EndVisits(ctx context.Context, execution string) error
}

// endUnusable stops what an execution may still run on this machine and deletes
// its journal, which can't say so itself.
func (s *Service) endUnusable(ctx context.Context, execution string) error {
	for name, placement := range s.placementsSnapshot() {
		if ender, ok := placement.(visitEnder); ok {
			if err := ender.EndVisits(ctx, execution); err != nil {
				return fmt.Errorf("home: ending execution %s on %s: %w", execution, name, err)
			}
		}
	}
	return s.coordinator.RemoveUnusable(execution)
}
