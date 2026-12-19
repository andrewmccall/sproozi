package home

import (
	"errors"
	"fmt"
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
// catalogue's earlier checkpoints, the executions' own, and the files of ended
// visits (ADR 0020). Whatever asks for room runs it first, and so do rm and the
// periodic release. Each part repeats safely, and one that fails is logged and
// keeps its files.
func (s *Service) reclaim() {
	superseded, err := s.collectCatalogArtifacts()
	if err == nil && s.coordinator != nil {
		err = s.coordinator.Collect(func(r session.Record) bool { return superseded[r.ID] })
	}
	s.noteProblem("reclaim", err, "Failed to delete checkpoints no session needs: %v\n",
		"Deleted checkpoints no session needs again\n")
	for name, placement := range s.placementsSnapshot() {
		if pruner, ok := placement.(visitPruner); ok {
			s.noteProblem("prune "+name, pruner.Prune(s.visitClosed),
				"Kept files of placement "+name+" that could not be judged: %v\n",
				"Judged every kept file of placement "+name+" again\n")
		}
	}
}

// visitClosed says whether nothing asks for l's visit again. A missing journal
// means that its session was removed, unless the catalogue still names the
// execution: then it was lost, and the visit's files may be all that is left.
func (s *Service) visitClosed(l session.Launch) (bool, error) {
	closed, err := s.coordinator.VisitClosed(l)
	if !os.IsNotExist(err) {
		return closed, err
	}
	texts, err := s.catalogTexts()
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, l.ExecutionID) }) {
		return false, errors.New("home: the execution's journal is missing, but a session names it")
	}
	return true, nil
}

// collectCatalogArtifacts deletes the checkpoints that no session's last stop
// names, and reports the executions whose sessions went on without them. A
// session whose entry can't be read keeps all that its text names, and nothing is
// deleted while a checkpoint that a session needs is missing.
func (s *Service) collectCatalogArtifacts() (map[string]bool, error) {
	dir, err := s.catalogDir()
	if err != nil {
		return nil, err
	}
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	superseded, needed := map[string]bool{}, ""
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
			text, err := readPrivate(filepath.Join(dir, entry.Name()), 1<<20)
			if err != nil {
				return nil, err
			}
			needed += string(text)
			continue
		}
		if digest := r.Committed.CheckpointDigest; digest != "" {
			if _, err = os.Stat(filepath.Join(dir, digest+".checkpoint")); err != nil {
				return nil, fmt.Errorf("home: the checkpoint of session %s: %w", id, err)
			}
			needed += digest
		}
		for _, execution := range r.Executions {
			if execution != r.Current && execution != r.Committed.Launch.ExecutionID {
				superseded[execution] = true
			}
		}
	}
	for _, entry := range entries {
		digest, ok := strings.CutSuffix(entry.Name(), ".checkpoint")
		if !ok || !validDigest(digest) || strings.Contains(needed, digest) {
			continue
		}
		if err = os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return superseded, nil
}
