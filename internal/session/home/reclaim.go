package home

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/session"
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
	s.noteProblem("reclaim", err, "Deleted no kept checkpoint, because a file that says which are needed can't be used: %v\n",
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
		return "; some of it may be unneeded, but stays until this file can be used: " + reason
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
		if !ok {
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
	return r.Current == execution || slices.Contains(r.Executions, execution)
}

// collectCheckpoints deletes the checkpoints and workspaces that no session
// needs, or nothing at all while a session, a journal or a checkpoint that one
// needs is missing or can't be used.
func (s *Service) collectCheckpoints() error {
	dir, err := s.catalogDir()
	if err != nil {
		return err
	}
	sessions, err := s.catalogEntries(dir)
	if err != nil {
		return err
	}
	// A session names an execution only once its journal exists, and rm deletes
	// the session first.
	journals, err := s.coordinator.List()
	if err != nil {
		return err
	}
	superseded := map[string]bool{}
	for _, r := range sessions {
		for _, execution := range r.Executions {
			if !slices.Contains(journals, execution) {
				if _, err = s.readCatalog(r.ID); os.IsNotExist(err) {
					break
				}
				return &session.HeldError{Path: filepath.Join(s.config.Directory, "journal", execution+".json"),
					Err: os.ErrNotExist}
			}
			superseded[execution] = execution != r.Current && execution != r.Committed.Launch.ExecutionID
		}
	}
	// A damaged checkpoint here may have its best copy among the executions'.
	if err = s.collectCatalogArtifacts(dir, false); err != nil {
		return err
	}
	if err = s.coordinator.Collect(func(r session.Record) bool { return superseded[r.ID] }); err != nil {
		return err
	}
	return s.collectCatalogArtifacts(dir, true)
}

// collectCatalogArtifacts checks that the catalogue holds the checkpoint of every
// session's last stop and, with remove, deletes the others.
func (s *Service) collectCatalogArtifacts(dir string, remove bool) error {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	sessions, err := s.catalogEntries(dir)
	if err != nil {
		return err
	}
	needed := map[string]bool{}
	for _, r := range sessions {
		digest := r.Committed.CheckpointDigest
		if digest == "" || needed[digest] {
			continue
		}
		needed[digest] = true
		if err = s.artifactIntact(dir, digest); err != nil {
			return &session.HeldError{Path: filepath.Join(dir, digest+".checkpoint"), Err: err}
		}
	}
	if !remove {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		digest, ok := strings.CutSuffix(entry.Name(), ".checkpoint")
		if !ok || !validDigest(digest) || needed[digest] {
			continue
		}
		if err = os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// artifactIntact reads a checkpoint once, the first time a clean-up relies on it,
// and then compares its size only. The caller holds storageMu.
func (s *Service) artifactIntact(dir, digest string) error {
	info, err := os.Stat(filepath.Join(dir, digest+".checkpoint"))
	if err != nil {
		return err
	}
	if size, ok := s.intact[digest]; ok && size == info.Size() {
		return nil
	}
	if _, err = s.catalogArtifact(digest); err != nil {
		return err
	}
	if s.intact == nil {
		s.intact = map[string]int64{}
	}
	s.intact[digest] = info.Size()
	return nil
}

// visitClosed says whether nothing asks for l's visit again. A missing journal
// means that its session was removed, unless the catalogue still names the
// execution: then it was lost, and the visit's files may be all that is left.
func (s *Service) visitClosed(l session.Launch) (bool, error) {
	closed, err := s.coordinator.VisitClosed(l)
	if !os.IsNotExist(err) {
		return closed, err
	}
	dir, err := s.catalogDir()
	if err != nil {
		return false, err
	}
	sessions, err := s.catalogEntries(dir)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(sessions, func(r localSession) bool { return r.names(l.ExecutionID) }) {
		return false, errors.New("home: the execution's journal is missing, but a session names it")
	}
	return true, nil
}
