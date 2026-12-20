package home

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
)

// visitPruner is implemented by placements that keep files of each visit on this
// machine.
type visitPruner interface {
	Prune(closed func(session.Launch) (bool, error)) error
}

// roomKeeper is implemented by placements that bound what they keep.
type roomKeeper interface {
	RoomFor(size int64) error
}

// reclaim deletes what stopping and resuming left that no session needs: the
// executions' own earlier checkpoints, the catalogue's, and the files of ended
// visits (ADR 0020). Whatever asks for room runs it first, and so do rm and the
// periodic release. Each part repeats safely, and one that fails is logged, keeps
// its files and is what held reports.
func (s *Service) reclaim() {
	if s.coordinator == nil {
		return
	}
	err := s.collectCheckpoints()
	s.noteProblem("reclaim", err, "Deleted no kept checkpoint: %v\n",
		"Deletes checkpoints that no session needs again\n")
	problems := []error{err}
	for name, placement := range s.placementsSnapshot() {
		if pruner, ok := placement.(visitPruner); ok {
			err = pruner.Prune(s.visitClosed)
			s.noteProblem("prune "+name, err, "Kept files of ended visits on "+name+" that can't be used: %v\n",
				"Every kept file of "+name+" can be used again\n")
			problems = append(problems, err)
		}
	}
	reason := ""
	if err = errors.Join(problems...); err != nil {
		reason = strings.ReplaceAll(err.Error(), "\n", "; ")
	}
	s.heldBy.Store(&reason)
}

// held says which files keep the last clean-up from deleting, or is "".
func (s *Service) held() string {
	if reason := s.heldBy.Load(); reason != nil {
		return *reason
	}
	return ""
}

// heldNote adds to a refusal for lack of room why clean-up makes none.
func (s *Service) heldNote() string {
	if reason := s.held(); reason != "" {
		return "; some of it may be unneeded, but nothing is cleaned up: " + reason
	}
	return ""
}

// catalogEntries reads every session. One that can't be used is a
// *session.HeldError, since what it needs is unknown.
func (s *Service) catalogEntries(dir string) ([]localSession, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var sessions []localSession
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !work.CanonicalID(id) {
			continue
		}
		r, err := s.readCatalog(id)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, &session.HeldError{Path: filepath.Join(dir, entry.Name()), Err: err}
		}
		sessions = append(sessions, r)
	}
	return sessions, nil
}

// names reports whether r says that execution is one of its own.
func (r localSession) names(execution string) bool {
	return execution != "" && (r.Current == execution || slices.Contains(r.Executions, execution))
}

// collectCheckpoints deletes the checkpoints and workspaces that no session
// needs, or nothing at all while any session is damaged: what that one needs, or
// could be repaired from, is unknown.
func (s *Service) collectCheckpoints() error {
	dir, err := s.catalogDir()
	if err != nil {
		return err
	}
	damaged, err := s.survey(dir)
	if err != nil {
		return err
	}
	if len(damaged) != 0 {
		texts := make([]string, len(damaged))
		for i, d := range damaged {
			texts[i] = d.text()
		}
		return errors.New(strings.Join(texts, "; "))
	}
	sessions, err := s.catalogEntries(dir)
	if err != nil {
		return err
	}
	needed := needs(sessions)
	if err = s.coordinator.Collect(func(id string) session.Need { return needed[id] }); err != nil {
		return err
	}
	return s.collectCatalogArtifacts(dir)
}

// collectCatalogArtifacts deletes the catalogue's checkpoints that no session's
// last stop names.
func (s *Service) collectCatalogArtifacts(dir string) error {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	sessions, err := s.catalogEntries(dir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		digest, ok := strings.CutSuffix(entry.Name(), ".checkpoint")
		if !ok || !validDigest(digest) ||
			slices.ContainsFunc(sessions, func(r localSession) bool { return r.Committed.CheckpointDigest == digest }) {
			continue
		}
		if err = os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// visitClosed says whether nothing asks for l's visit again. Without a journal that
// can be used, that is so if the session went on without the execution or has its
// checkpoint, or if it was removed: then nothing names the execution and its
// journal is gone.
func (s *Service) visitClosed(l session.Launch) (bool, error) {
	closed, err := s.coordinator.VisitClosed(l)
	if !os.IsNotExist(err) && !errors.Is(err, session.ErrJournalInvalid) {
		return closed, err
	}
	dir, entriesErr := s.catalogDir()
	if entriesErr != nil {
		return false, entriesErr
	}
	sessions, entriesErr := s.catalogEntries(dir)
	if entriesErr != nil {
		return false, entriesErr
	}
	need, named := needs(sessions)[l.ExecutionID]
	if named && need != session.NeedLast || !named && os.IsNotExist(err) {
		return true, nil
	}
	return false, fmt.Errorf("home: the execution's journal can't be used: %w", err)
}
