package home

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
)

// damage is a session that can't go on, because a file of its own can't be used:
// its catalogue entry, the journal of its current execution, or what it starts
// again from. Other sessions never depend on it. Only newDamage makes one.
type damage struct {
	verdict
	// id is the session's, or that of an execution no session is known to have.
	id string
	// entry is nil when the catalogue entry is what can't be used.
	entry *localSession
	// execution is the one that may still run, if known.
	execution string
	// clusterUnknown says that the journal of what it may still run is lost, so
	// nothing here tells whether that is in a cluster.
	clusterUnknown bool
	// stillRunning says that it has a container running on this machine.
	stillRunning bool
	// remoteOpen says that the gateway may serve its remote control.
	remoteOpen bool
}

// newDamage describes what keeps session id from going on: the file at path gave err.
// execution is what it may still run, or "".
func (s *Service) newDamage(id, path string, err error, entry *localSession, execution string) *damage {
	d := &damage{verdict: judge(path, err), id: id, entry: entry, execution: execution}
	if execution != "" {
		_, lost := s.coordinator.Inspect(execution)
		d.clusterUnknown = lost != nil
	}
	for _, execution := range s.executionsOf(id, entry) {
		runs := s.runsHere(execution)
		d.stillRunning = d.stillRunning || runs
		r, err := s.coordinator.Inspect(execution)
		d.remoteOpen = d.remoteOpen || r.RemoteOn() || err != nil && runs
	}
	return d
}

// visitRunner is implemented by placements that can tell from their own records
// whether an execution has a visit that isn't known to have stopped.
type visitRunner interface {
	Runs(execution string) bool
}

// executionsOf are the executions that session id is known to have. Without its
// entry, its journals tell, and id may be an execution's own.
func (s *Service) executionsOf(id string, entry *localSession) []string {
	if entry != nil {
		return entry.allExecutions()
	}
	executions := []string{id}
	if journals, err := s.coordinator.List(); err == nil {
		for _, journal := range journals {
			if r, err := s.coordinator.Inspect(journal); err == nil && r.Session == id {
				executions = append(executions, journal)
			}
		}
	}
	return executions
}

// runsHere reports whether the execution still has a container on this machine.
func (s *Service) runsHere(execution string) bool {
	for _, placement := range s.placementsSnapshot() {
		if runner, ok := placement.(visitRunner); ok && runner.Runs(execution) {
			return true
		}
	}
	return false
}

// next is the way out: rm only for a session whose content is proven lost.
func (d *damage) next() string {
	if d.phase == PhaseDamaged {
		return "sproozi rm " + d.id
	}
	return d.fix
}

// text names the session, what is wrong and the way out.
func (d *damage) text() string {
	switch {
	case d.phase == PhaseDamaged:
		return fmt.Sprintf("session %s is damaged: %s; %q deletes it and what is left of its work", d.id, d.problem, d.next())
	case d.phase == PhaseNeedsUpdate:
		return fmt.Sprintf("session %s needs a newer Sproozi: %s; %s to use or remove it", d.id, d.problem, d.fix)
	case d.fix != "":
		return fmt.Sprintf("session %s can't be used now: %s; to use or remove it: %s", d.id, d.problem, d.fix)
	}
	return fmt.Sprintf("session %s can't be used now: %s; correct that, then try again", d.id, d.problem)
}

func (d *damage) refusal() error { return rejectedError("home: " + d.text()) }

func (d *damage) status() Status {
	status := Status{ID: d.id, Ownership: ownershipHome, Phase: string(d.phase), InitialStage: string(d.phase),
		Problem: d.problem, Next: d.next(), ExecutionID: d.execution, ClusterUnknown: d.clusterUnknown,
		StillRunning: d.stillRunning}
	// Only its harness, when known, can tell that it never had remote control.
	status.RemoteUnknown = d.remoteOpen || d.clusterUnknown
	if r := d.entry; r != nil {
		status.Association = r.Original.Association
		status.ExecutionID = cmp.Or(r.Current, r.Committed.Launch.ExecutionID)
		status.Harness = cmp.Or(r.Original.Harness, r.Committed.Launch.Harness)
		status.Placement, status.Login = r.Committed.Launch.Placement, r.Committed.Launch.Login
		if !r.Claimed {
			status.Ownership = ownershipSource
		}
		if status.Harness != "" && harness.RemoteControlled(status.Harness) == nil {
			status.RemoteUnknown = false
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
			return s.entryDamage(dir, id, err)
		}
		path := filepath.Join(dir, id+".json")
		if err = s.unusable(dir, r); err == nil {
			_, err = s.catalogStatus(r)
		}
		if err == nil {
			return nil
		}
		if held, ok := errors.AsType[*session.HeldError](err); ok {
			path, err = held.Path, held.Err
		}
		if again, againErr := s.readCatalog(id); againErr == nil && reflect.DeepEqual(r, again) {
			return s.newDamage(id, path, err, &r, r.Current)
		}
	}
	return nil
}

// entryDamage is the damage of a session whose entry gave err. If the journal of its
// first execution, which has its ID, can't be used either but may be whole, that comes
// first: rm would delete it.
func (s *Service) entryDamage(dir, id string, err error) *damage {
	d := s.newDamage(id, filepath.Join(dir, id+".json"), err, nil, "")
	if _, journalErr := s.coordinator.Inspect(id); journalErr != nil {
		journal := s.newDamage(id, filepath.Join(s.config.Directory, journalDirectory, id+".json"), journalErr, nil, id)
		if d.phase == PhaseDamaged && journal.phase != PhaseDamaged {
			return journal
		}
		d.clusterUnknown = true
	}
	return d
}

// damageError returns why q's session is damaged in place of the error that this
// gave. rm's own error is what keeps a damaged session from being removed, and
// remote-off's says what to do instead. A cancel that damage prevents still
// switches remote control off.
func (s *Service) damageError(ctx context.Context, q Request, err error) error {
	if q.Action == ActionStart || q.Action == ActionRemove || q.Action == ActionRemoteOff {
		return err
	}
	d := s.damageOf(q.ID)
	if d == nil {
		return err
	}
	if q.Action != ActionCancel || !d.status().RemoteUnknown {
		return d.refusal()
	}
	closed := "its remote control is off"
	if _, failed := s.closeRemote(ctx, q.ID, session.RemoteSwitchOff, ""); failed != nil {
		closed = "its remote control may still be on: " + strings.TrimPrefix(failed.Error(), "home: ")
	}
	return rejectedError(d.refusal().Error() + "; " + closed)
}

// remoteCloser is implemented by placements that can switch an execution's remote
// control off from their own records. found reports that it has a visit there.
type remoteCloser interface {
	CloseRemote(ctx context.Context, execution string) (found bool, err error)
}

// closeRemote carries out an order that closes the gateway to session id's remote
// control, also when a file of the session can't be used.
func (s *Service) closeRemote(ctx context.Context, id string, order session.RemoteOrder, command string) (harness.RemoteStatus, error) {
	off := harness.RemoteStatus{State: harness.RemoteOff}
	var entry *localSession
	if r, err := s.readCatalog(id); err == nil {
		entry = &r
	}
	var unread error
	for _, execution := range s.executionsOf(id, entry) {
		r, err := s.coordinator.Inspect(execution)
		if err == nil && r.Active != nil {
			controller, ok := s.placement(r.Active.Launch.Placement).(session.RemoteController)
			if !ok {
				return harness.RemoteStatus{}, errors.New("home: remote control is unavailable where the session runs")
			}
			return s.coordinator.SwitchRemote(ctx, controller, r.Active.Launch, r.Active.Incarnation, order, command)
		}
		if err == nil {
			continue
		}
		if order == session.RemoteUndo {
			// The lost journal has what was on before the command.
			return harness.RemoteStatus{}, err
		}
		bounded, cancel := order.Bound(ctx)
		defer cancel()
		for _, placement := range s.placementsSnapshot() {
			closer, ok := placement.(remoteCloser)
			if !ok {
				continue
			}
			found, err := closer.CloseRemote(bounded, execution)
			if found {
				return off, err
			}
			unread = errors.Join(unread, err)
		}
	}
	if unread != nil {
		return harness.RemoteStatus{}, unread
	}
	if d := s.damageOf(id); d != nil && d.clusterUnknown {
		return harness.RemoteStatus{}, rejectedError(fmt.Sprintf("home: nothing of session %s runs on this machine, and "+
			"the file that would tell whether it runs in a cluster can't be used: %s. If you moved it to a cluster, its "+
			"run is the one that \"kubectl get agentruns -A\" lists with a name that starts with session- and the "+
			"execution %s; deleting that run ends it", id, d.problem, cmp.Or(d.execution, id)))
	}
	if order == session.RemoteUndo {
		return off, nil
	}
	return harness.RemoteStatus{}, cmp.Or(s.attachProblem(ctx, id), errors.New("home: the session is not running"))
}

func (s *Service) executionDamage(dir, id string) *damage {
	execution, err := s.coordinator.Intact(id)
	held, ok := errors.AsType[*session.HeldError](err)
	if !ok || errors.Is(err, os.ErrNotExist) && filepath.Base(held.Path) == id+".json" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var unread *damage
	for _, entry := range entries {
		owner, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !work.CanonicalID(owner) {
			continue
		}
		r, err := s.readCatalog(owner)
		if err == nil && r.names(id) || err != nil && execution.Session == owner {
			return s.damageOf(owner)
		}
		if err != nil && unread == nil {
			unread = s.damageOf(owner)
		}
	}
	// A journal that names no session may be of the one whose entry may be whole, which
	// may need it or have gone on without it.
	if execution.ID == "" && unread != nil && unread.phase != PhaseDamaged {
		return unread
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
		if err != nil || current.Phase != session.PhaseIdle {
			return err
		}
		if len(current.Visits) != 0 {
			return s.accepted(current)
		}
	}
	if digest := r.Committed.CheckpointDigest; digest != "" {
		if err := s.artifactIntact(dir, digest); err != nil {
			return err
		}
		return s.acceptedFile(filepath.Join(dir, digest+".checkpoint"), digest)
	}
	if execution := r.Committed.Launch.ExecutionID; r.names(execution) {
		stopped, err := s.coordinator.Intact(execution)
		if err != nil {
			return err
		}
		return s.accepted(stopped)
	}
	return nil
}

// accepted checks that this release can use the checkpoint that an execution kept.
func (s *Service) accepted(r session.Record) error {
	if r.Checkpoint.Path == "" {
		return nil
	}
	digest := r.Checkpoint.Metadata.SHA256
	return s.acceptedFile(filepath.Join(s.config.Directory, journalDirectory, "checkpoints", digest+".json"), digest)
}

// acceptedFile reads a checkpoint the first time only.
func (s *Service) acceptedFile(path, digest string) error {
	s.describedMu.Lock()
	_, known := s.described[digest]
	s.describedMu.Unlock()
	if known {
		return nil
	}
	data, err := readPrivate(path, MaxCheckpointBytes)
	if err == nil {
		_, _, err = s.checkpointInfo(session.Stopped{CheckpointDigest: digest, Checkpoint: data})
	}
	if err != nil {
		return &session.HeldError{Path: path, Err: err}
	}
	return nil
}

// artifactIntact checks a checkpoint of the catalogue. It reads it once, the first
// time, and then compares its size only. One whose content is lost is repaired from the
// copy of the execution that kept it, if that is whole.
func (s *Service) artifactIntact(dir, digest string) error {
	path := filepath.Join(dir, digest+".checkpoint")
	check := func() error {
		now, err := privatefs.Size(path)
		if err != nil {
			return err
		}
		if size, ok := s.intact[digest]; ok && size == now {
			return nil
		}
		if _, err = readArtifact(dir, digest); err != nil {
			return err
		}
		if s.intact == nil {
			s.intact = map[string]int64{}
		}
		s.intact[digest] = now
		return nil
	}
	s.storageMu.Lock()
	err := check()
	s.storageMu.Unlock()
	if err == nil {
		return nil
	}
	if judge(path, err).phase != PhaseDamaged {
		return &session.HeldError{Path: path, Err: err}
	}
	data, copyErr := s.coordinator.CheckpointCopy(digest)
	if copyErr != nil {
		// The copy may be whole too, if it only can't be read now.
		saved := filepath.Join(s.config.Directory, journalDirectory, "checkpoints", digest+".json")
		if judge(saved, copyErr).phase != PhaseDamaged {
			path, err = saved, copyErr
		}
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
