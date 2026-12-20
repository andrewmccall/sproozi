package session

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/privatefs"
)

// ErrNotRemovable matches a removal refused because the execution still has a
// writer, an operation in progress or unsettled usage.
var ErrNotRemovable = errors.New("session: execution is not stopped and settled")

// ErrBusy matches a removal that found an operation in progress on one of the
// executions it removes.
var ErrBusy = errors.New("session: another operation is in progress; try again")

// Removable reports whether an execution has stopped, settled its usage and
// has nothing in progress, so deleting its journal loses no authority or
// accounting evidence that is still needed. A loaded record's phase always
// describes its structure, so its phase alone decides.
func Removable(r Record) bool { return r.Phase.Settled() }

// RemovalRefusal says why the session id, whose execution is in phase,
// cannot be removed yet and which command allows it. command spells a
// command, such as "recover", for the session. The CLI uses these words for
// a remote executor's sessions; home's service refuses from its own
// next-steps table (internal/session/home/phase.go).
func RemovalRefusal(id string, phase Phase, command func(name string) string) string {
	switch {
	case phase.Unresolved():
		return fmt.Sprintf("session %s has unfinished work (%s); run \"%s\", then remove it", id, phase,
			command("recover"))
	case phase == PhaseActive || phase == PhaseStopping:
		return fmt.Sprintf("session %s is running; stop it with \"%s\" or \"%s\" first", id, command("stop"),
			command("cancel"))
	}
	return fmt.Sprintf("session %s is %s; wait for it to finish, then remove it", id, phase)
}

// HeldError is a clean-up that deleted nothing, because the file Path can't be
// used and what it needs is unknown.
type HeldError struct {
	Path string
	Err  error
}

func (e *HeldError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Err) }
func (e *HeldError) Unwrap() error { return e.Err }

// Remove deletes stopped executions' journals, then every retained workspace,
// checkpoint and profile that no remaining journal and no operation in progress
// names. A *HeldError says that the journals are gone and the content stays.
func (c *Coordinator) Remove(ids []string) error {
	if err := c.RemoveJournals(ids, func() error { return nil }); err != nil {
		return err
	}
	return c.collect(nil)
}

// RemoveJournals deletes stopped executions' journals and leaves what they named
// to Collect. release, which drops the caller's own record of the session, runs
// once every execution is known to be removable, before any journal is deleted.
//
// It takes only the removed executions' own locks, in ID order, so it
// runs beside operations on other executions however long they wait for a
// native turn. It waits at most a few seconds for an operation on one of the
// removed executions, then reports ErrBusy. Content clean-up runs under the
// content lock, which operations take only while they write content and
// while they forget what they wrote (see Coordinator.fresh), never across a
// placement call.
func (c *Coordinator) RemoveJournals(ids []string, release func() error) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return err
	}
	unlock, err := c.lockJournals(ids, 5*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	return c.removeJournals(ids, release)
}

// Need is what an execution's owner still needs of its retained content.
type Need int

const (
	// NeedLast is what it starts again from: the checkpoint of its last stop, or
	// with none its workspace.
	NeedLast Need = iota
	// NeedCopy is the same, as a second copy of what the owner keeps itself, so a
	// damaged one matters to nobody.
	NeedCopy
	// NeedNothing is an execution its session went on without.
	NeedNothing
)

// Collect deletes the retained content that nothing needs any more while its
// execution stays. An execution in progress needs all that its journal names.
// If a journal that says what is needed can't be used, or what a stopped
// execution needs is missing or damaged, nothing is deleted and the error is a
// *HeldError.
func (c *Coordinator) Collect(need func(id string) Need) error { return c.collect(need) }

// Intact returns an execution's record once its journal, and what it starts again
// from if it stopped, can be used; otherwise the error is a *HeldError.
func (c *Coordinator) Intact(id string) (Record, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return Record{}, err
	}
	c.content.Lock()
	defer c.content.Unlock()
	r, err := c.load(id)
	if err != nil {
		return r, &HeldError{filepath.Join(c.dir, id+".json"), err}
	}
	if path := r.startsFrom(); path != "" && r.Phase == PhaseIdle {
		if err = c.intact(path); err != nil {
			return r, &HeldError{filepath.Join(c.dir, path), err}
		}
	}
	return r, nil
}

// CheckpointCopy returns the checkpoint with this digest, if an execution kept it.
func (c *Coordinator) CheckpointCopy(digest string) ([]byte, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return nil, err
	}
	data, err := readFile(filepath.Join(c.dir, checkpointPath(digest)), c.maxCheckpoint)
	if err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return nil, errContentChanged
	}
	return data, err
}

var errContentChanged = errors.New("session: retained content changed")

// startsFrom names the content that a stopped execution starts again from.
func (r Record) startsFrom() string {
	switch {
	case r.hasCheckpoint():
		return checkpointPath(r.Checkpoint.Metadata.SHA256)
	case r.Workspace != "":
		return workspacePath(r.Workspace)
	}
	return ""
}

// RemoveUnusable deletes the journal of an execution that can't be loaded, so
// that its session can be removed. The caller has ended what it may still run.
func (c *Coordinator) RemoveUnusable(id string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return err
	}
	unlock, err := c.lockJournals([]string{id}, 5*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err = c.load(id); err == nil {
		return fmt.Errorf("session: the journal of execution %s can be used", id)
	}
	if err = os.Remove(filepath.Join(c.dir, id+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return privatefs.SyncDir(c.dir)
}

// VisitClosed reports whether the execution's journal is done with l's visit: the
// operation that made it ended, and the visit is not the active one, so what its
// stop kept is stored here and no operation asks its placement again. A missing
// journal is os.ErrNotExist.
func (c *Coordinator) VisitClosed(l Launch) (bool, error) {
	r, err := c.Inspect(l.ExecutionID)
	if err != nil {
		return false, err
	}
	for _, op := range r.Operations {
		if op.ID == l.OperationID && op.Launch != nil && SameLaunch(*op.Launch, l) {
			return op.done() && (r.Active == nil || r.Active.Launch.OperationID != l.OperationID), nil
		}
	}
	return false, errors.New("session: the execution's journal doesn't name this visit")
}

// removeJournals deletes the journals of executions whose locks the caller
// holds, once each is removable and release has run.
func (c *Coordinator) removeJournals(ids []string, release func() error) error {
	for _, id := range ids {
		r, err := c.load(id)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !Removable(r) {
			return fmt.Errorf("%w: %s is %s", ErrNotRemovable, id, r.Phase)
		}
	}
	if err := release(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := os.Remove(filepath.Join(c.dir, id+".json")); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return privatefs.SyncDir(c.dir)
}

// collect is Collect; without need, each journal needs all it names. It
// holds the content lock, so no operation writes content or forgets what it
// wrote while the journals are read.
func (c *Coordinator) collect(need func(id string) Need) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return err
	}
	c.content.Lock()
	defer c.content.Unlock()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	// Content is named by its SHA-256 digest, which every record that uses it
	// contains, so a digest no record contains is unreferenced.
	var references, last []string
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validUUID(id) {
			continue
		}
		needs := NeedLast
		if need != nil {
			needs = need(id)
		}
		if needs == NeedNothing {
			continue
		}
		r, err := c.load(id)
		if os.IsNotExist(err) || err != nil && needs == NeedCopy {
			// Removed beside this clean-up, or only a copy.
			continue
		}
		if err != nil {
			return &HeldError{filepath.Join(c.dir, entry.Name()), err}
		}
		switch {
		case need == nil || !r.Phase.Settled():
			text, err := json.Marshal(r)
			if err != nil {
				return err
			}
			references = append(references, string(text))
		case needs == NeedLast && r.Phase == PhaseIdle && r.startsFrom() != "":
			last = append(last, r.startsFrom())
		default:
			references = append(references, r.startsFrom())
		}
	}
	references = append(references, last...)
	c.freshMu.Lock()
	for _, paths := range c.fresh {
		references = append(references, paths...)
	}
	c.freshMu.Unlock()
	var unneeded []string
	for _, dir := range []string{checkpointsDir, workspacesDir, profilesDir} {
		files, err := os.ReadDir(filepath.Join(c.dir, dir))
		if err != nil {
			return err
		}
		for _, file := range files {
			digest, _, _ := strings.Cut(file.Name(), ".")
			if validDigest(digest) && !slices.ContainsFunc(references, func(text string) bool { return strings.Contains(text, digest) }) {
				unneeded = append(unneeded, filepath.Join(c.dir, dir, file.Name()))
			}
		}
	}
	// An earlier checkpoint may be the best that is left of a damaged last one.
	for _, path := range last {
		if err = c.intact(path); err != nil {
			return &HeldError{filepath.Join(c.dir, path), err}
		}
	}
	for _, path := range unneeded {
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// intact checks that content has the digest in its name. It reads it once, the
// first time a clean-up relies on it, and then compares its size only. The caller
// holds the content lock.
func (c *Coordinator) intact(path string) error {
	info, err := os.Stat(filepath.Join(c.dir, path))
	if err != nil {
		return err
	}
	if size, ok := c.checked[path]; ok && size == info.Size() {
		return nil
	}
	data, err := readFile(filepath.Join(c.dir, path), c.maxCheckpoint)
	if err != nil {
		return err
	}
	if digest, _, _ := strings.Cut(filepath.Base(path), "."); fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return errContentChanged
	}
	if c.checked == nil {
		c.checked = map[string]int64{}
	}
	c.checked[path] = int64(len(data))
	return nil
}

// lockJournals takes the executions' locks in ID order, waiting at most wait
// in all, and never blocks operations on other executions.
func (c *Coordinator) lockJournals(ids []string, wait time.Duration) (func(), error) {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var unlocks []func()
	unlock := func() {
		for _, v := range slices.Backward(unlocks) {
			v()
		}
	}
	deadline := time.Now().Add(wait)
	for _, id := range sorted {
		if !validUUID(id) {
			unlock()
			return nil, errors.New("session: invalid session ID")
		}
		for {
			if u, ok := c.journals.TryLock(id); ok {
				unlocks = append(unlocks, u)
				break
			}
			if time.Now().After(deadline) {
				unlock()
				return nil, ErrBusy
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return unlock, nil
}
