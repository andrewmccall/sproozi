package home

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
)

// damage is a session that can't go on, because a file of its own can't be used:
// its catalogue entry, the journal of its current execution, or what it starts
// again from. Other sessions never depend on it, and rm removes it.
type damage struct {
	// id is the session's, or that of an execution no session is known to have.
	id   string
	path string
	err  error
	// entry is nil when the catalogue entry is what can't be used.
	entry *localSession
	// newer says that the file is whole, but isn't one this release accepts.
	newer bool
	// clusterUnknown says that the journal of what it may still run is lost, so
	// nothing here tells whether that is in a cluster.
	clusterUnknown bool
}

// updateFirst gets out of a session that a newer release wrote.
const updateFirst = "update Sproozi"

// newDamage describes what keeps session id from going on. execution is what it may
// still run, or "".
func (s *Service) newDamage(id, path string, err error, entry *localSession, execution string) *damage {
	d := &damage{id: id, path: path, err: err, entry: entry, newer: newerFile(path)}
	if execution != "" {
		_, lost := s.coordinator.Inspect(execution)
		d.clusterUnknown = lost != nil
	}
	return d
}

// newerFile reports whether a refused entry or journal is a whole one that a newer
// release may have written: it is complete JSON, names itself, and its version isn't
// an earlier one. What a crash or a bad disk leaves is cut short or empty.
func newerFile(path string) bool {
	id, ok := strings.CutSuffix(filepath.Base(path), ".json")
	if !ok || !work.CanonicalID(id) {
		return false
	}
	known := catalogVersion
	if filepath.Base(filepath.Dir(path)) == journalDirectory {
		known = session.JournalVersion
	}
	var head struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
	}
	data, err := readPrivate(path, 8<<20)
	return err == nil && json.Unmarshal(data, &head) == nil &&
		(head.Version > known || head.Version == known && head.ID == id)
}

// removable reports damage that stays. A file the system would not read just now,
// such as one without permission, may be whole.
func (d *damage) removable() bool {
	errno, ok := errors.AsType[syscall.Errno](d.err)
	return !ok || errno == syscall.ENOENT
}

func (d *damage) reason() string {
	if d.newer {
		return fmt.Sprintf("%s is whole, but this release can't use it, so a newer one probably wrote it: %v", d.path, d.err)
	}
	return fmt.Sprintf("%s can't be used: %v", d.path, d.err)
}

func (d *damage) phase() Phase {
	if d.newer {
		return PhaseNeedsUpdate
	}
	return PhaseDamaged
}

func (d *damage) next() string {
	if d.newer {
		return updateFirst
	}
	if !d.removable() {
		return ""
	}
	return "sproozi rm " + d.id
}

// text names the session, what is wrong and the way out.
func (d *damage) text() string {
	if d.newer {
		return "session " + d.id + " needs a newer Sproozi: " + d.reason() + "; " + updateFirst + " to use or remove it"
	}
	text := "session " + d.id + " is damaged: " + d.reason()
	if next := d.next(); next != "" {
		return text + fmt.Sprintf("; %q deletes it and what is left of its work", next)
	}
	return text + "; correct that, then try again"
}

func (d *damage) refusal() error { return rejectedError("home: " + d.text()) }

func (d *damage) status() Status {
	status := Status{ID: d.id, Ownership: ownershipHome, Phase: string(d.phase()), InitialStage: string(d.phase()),
		Problem: d.reason(), Next: d.next(), ClusterUnknown: d.clusterUnknown}
	if r := d.entry; r != nil {
		status.Association, status.ExecutionID = r.Original.Association, cmp.Or(r.Current, r.Committed.Launch.ExecutionID)
		status.Harness = cmp.Or(r.Original.Harness, r.Committed.Launch.Harness)
		status.Placement, status.Login = r.Committed.Launch.Placement, r.Committed.Launch.Login
		if !r.Claimed {
			status.Ownership = ownershipSource
		}
	}
	return status
}

// damageOf says what keeps session id from going on, or is nil. An execution whose
// journal can't be used is damaged itself if no session names it.
func (s *Service) damageOf(id string) *damage {
	dir, err := s.catalogDir()
	if err != nil || !work.CanonicalID(id) {
		return nil
	}
	// A command may replace what this reads, so damage counts only if the entry
	// stayed the same.
	for range 3 {
		r, err := s.readCatalog(id)
		if os.IsNotExist(err) {
			return s.executionDamage(dir, id)
		}
		if err != nil {
			return s.newDamage(id, filepath.Join(dir, id+".json"), err, nil, id)
		}
		err = s.unusable(dir, r)
		held, ok := errors.AsType[*session.HeldError](err)
		if !ok {
			return nil
		}
		if again, err := s.readCatalog(id); err == nil && reflect.DeepEqual(r, again) {
			return s.newDamage(id, held.Path, held.Err, &r, r.Current)
		}
	}
	return nil
}

// damageError returns why q's session is damaged in place of the error that this
// gave. rm's own error is what keeps a damaged session from being removed.
func (s *Service) damageError(q Request, err error) error {
	if q.Action == ActionStart || q.Action == ActionRemove {
		return err
	}
	if d := s.damageOf(q.ID); d != nil {
		return d.refusal()
	}
	return err
}

func (s *Service) executionDamage(dir, id string) *damage {
	_, err := s.coordinator.Intact(id)
	held, ok := errors.AsType[*session.HeldError](err)
	if !ok || errors.Is(err, os.ErrNotExist) && filepath.Base(held.Path) == id+".json" {
		return nil
	}
	sessions, _ := s.catalogEntries(dir)
	for _, r := range sessions {
		if r.names(id) {
			return s.damageOf(r.ID)
		}
	}
	return s.newDamage(id, held.Path, held.Err, nil, id)
}

// unusable is the *session.HeldError of the first file that r can't go on without.
// A running session needs its journal only: its next stop keeps its work anew. The
// journal of an execution that r went on without, or whose checkpoint the catalogue
// has too, keeps nothing from going on.
func (s *Service) unusable(dir string, r localSession) error {
	if r.Claimed && r.Current != "" {
		current, err := s.coordinator.Intact(r.Current)
		if err != nil || current.Phase != session.PhaseIdle || len(current.Visits) != 0 {
			return err
		}
	}
	if digest := r.Committed.CheckpointDigest; digest != "" {
		return s.artifactIntact(dir, digest)
	}
	if execution := r.Committed.Launch.ExecutionID; r.names(execution) {
		_, err := s.coordinator.Intact(execution)
		return err
	}
	return nil
}

// artifactIntact checks a checkpoint of the catalogue. It reads it once, the first
// time, and then compares its size only. A damaged one is repaired from the copy of
// the execution that kept it, if that is whole.
func (s *Service) artifactIntact(dir, digest string) error {
	path := filepath.Join(dir, digest+".checkpoint")
	check := func() error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if size, ok := s.intact[digest]; ok && size == info.Size() {
			return nil
		}
		if _, err = readArtifact(dir, digest); err != nil {
			return err
		}
		if s.intact == nil {
			s.intact = map[string]int64{}
		}
		s.intact[digest] = info.Size()
		return nil
	}
	s.storageMu.Lock()
	err := check()
	s.storageMu.Unlock()
	if err == nil {
		return nil
	}
	data, copyErr := s.coordinator.CheckpointCopy(digest)
	if copyErr != nil {
		return &session.HeldError{Path: path, Err: err}
	}
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	if err = s.writeCatalog(dir, digest+".checkpoint", data); err != nil {
		return &session.HeldError{Path: path, Err: err}
	}
	s.logf("Repaired the kept checkpoint %s from its execution's copy\n", path)
	return check()
}

// needs says what each execution that a session names is still needed for.
func needs(sessions []localSession) map[string]session.Need {
	out := map[string]session.Need{}
	for _, r := range sessions {
		for _, execution := range r.Executions {
			out[execution] = session.NeedNothing
		}
		if execution := r.Committed.Launch.ExecutionID; r.names(execution) {
			out[execution] = session.NeedLast
			if r.Committed.CheckpointDigest != "" {
				out[execution] = session.NeedCopy
			}
		}
		if r.Current != "" {
			out[r.Current] = session.NeedLast
		}
	}
	return out
}

// survey finds every damaged session, and every execution whose journal can't be
// used and that no session is known to have.
func (s *Service) survey(dir string) ([]*damage, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	journals, err := s.coordinator.List()
	if err != nil {
		return nil, err
	}
	var found []*damage
	seen := map[string]bool{}
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			journals = append(journals, id)
		}
	}
	slices.Sort(journals)
	for _, id := range slices.Compact(journals) {
		if d := s.damageOf(id); d != nil && !seen[d.id] {
			seen[d.id] = true
			found = append(found, d)
		}
	}
	return found, nil
}
