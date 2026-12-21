package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session/internal/lifecycle"
)

// JournalVersion 2 starts each execution at its first visit. Version 1
// journals, which began at an imported stopped visit, are not read.
const JournalVersion = 2
const maxJournalBytes = int64(1 << 20)
const maxOperations = 1000
const checkpointsDir = "checkpoints"
const workspacesDir = "workspaces"
const profilesDir = "profiles"

func checkpointPath(digest string) string { return filepath.Join(checkpointsDir, digest+".json") }
func workspacePath(digest string) string  { return filepath.Join(workspacesDir, digest+".workspace") }
func profilePath(digest string) string {
	return filepath.Join(profilesDir, strings.TrimPrefix(digest, "sha256:")+".tar.gz")
}

// Coordinator exclusively owns one protected directory and its placements.
// Close releases the cross-process lock. Placement implementations enforce the
// actual runtime/authority fences; a private Go value alone supplies no fence.
type Coordinator struct {
	dir        string
	placements map[string]Placement
	// placementsMu guards placements, which AddPlacement extends at runtime.
	placementsMu  sync.RWMutex
	maxCheckpoint int64
	lock          *os.File
	mu            sync.RWMutex
	journals      JournalLocks
	remote        remoteSwitches
	// content orders writing retained content against its clean-up. An
	// operation holds it shared only while it writes content and records
	// it in fresh, and while it forgets what it recorded; Remove's clean-up
	// holds it exclusively. Nobody holds it across a placement call.
	content sync.RWMutex
	// fresh is the content each execution's operation in progress has
	// written, by execution ID, which its journal may not name yet. It is
	// forgotten when the operation releases the execution's lock, after it
	// has saved the journal that names the content, or failed to.
	fresh   map[string][]string
	freshMu sync.Mutex
	// checked is the size of the content a clean-up has found intact, by path;
	// content guards it.
	checked  map[string]int64
	graceful lifecycle.Control
	// waiting is what each execution's last attempt to stop waited for. Only
	// memory holds it: an older coordinator refuses a journal with a field it
	// doesn't know.
	waiting sync.Map
	closed  bool
	// now reads the clock for original-deadline checks.
	now func() time.Time
	// profile archives the user's current profile for a new visit; an empty
	// digest means there is none.
	profile func() (archive []byte, digest string, err error)
}

// AddPlacement names another destination after Open, such as a remote executor
// reached for the first time. An existing name keeps its placement: a name
// recorded in a journal must not silently change implementation.
func (c *Coordinator) AddPlacement(name string, p Placement) error {
	if !validName(name) || p == nil {
		return errors.New("session: invalid placement")
	}
	c.placementsMu.Lock()
	defer c.placementsMu.Unlock()
	if _, ok := c.placements[name]; !ok {
		c.placements[name] = p
	}
	return nil
}

// placement looks up a destination by name.
func (c *Coordinator) placement(name string) (Placement, bool) {
	c.placementsMu.RLock()
	defer c.placementsMu.RUnlock()
	p, ok := c.placements[name]
	return p, ok
}

// Option configures a coordinator when it opens.
type Option func(*Coordinator)

// WithClock replaces the wall clock that deadline checks read. It is for
// tests that pass a deadline without waiting for it; production code opens
// a coordinator without options, so deadlines are judged against time.Now
// alone. It is fixed when Open returns.
func WithClock(now func() time.Time) Option { return func(c *Coordinator) { c.now = now } }

// Open takes a nonblocking owner lock. Existing directories/files must be private
// and owned by this user. Destination names are configured here, never imported
// from checkpoint contents or an untrusted HTTP request's resource options.
func Open(dir string, placements map[string]Placement, maxCheckpointBytes int64, options ...Option) (*Coordinator, error) {
	if maxCheckpointBytes <= 0 || len(placements) == 0 {
		return nil, errors.New("session: checkpoint limit and placements required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = privatefs.EnsureDir(dir); err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	configured := make(map[string]Placement, len(placements))
	for name, p := range placements {
		if !validName(name) || p == nil {
			return nil, errors.New("session: invalid placement")
		}
		configured[name] = p
	}
	lock, err := privatefs.Lock(filepath.Join(dir, "owner.lock"))
	if err != nil {
		return nil, fmt.Errorf("session: coordinator already owned: %w", err)
	}
	c := &Coordinator{dir: dir, placements: configured, maxCheckpoint: maxCheckpointBytes, lock: lock, now: time.Now}
	for _, option := range options {
		option(c)
	}
	for _, name := range []string{checkpointsDir, workspacesDir, profilesDir} {
		sub := filepath.Join(dir, name)
		if err = privatefs.EnsureDir(sub); err != nil {
			_ = c.Close()
			return nil, err
		}
		if err = privatefs.Check(sub, true); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

// SetProfileSource archives the user's profile when each move creates its
// launch. Retries reuse the journaled launch and its retained archive.
func (c *Coordinator) SetProfileSource(source func() ([]byte, string, error)) { c.profile = source }

// ProfileArchive returns a retained profile archive by digest.
func (c *Coordinator) ProfileArchive(digest string) ([]byte, error) {
	if !agentprofile.ValidDigest(digest) {
		return nil, errors.New("session: invalid profile digest")
	}
	return readFile(filepath.Join(c.dir, profilePath(digest)), agentprofile.MaxArchiveBytes)
}

// retainProfile archives the current profile for a new launch.
func (c *Coordinator) retainProfile(execution string) (string, error) {
	if c.profile == nil {
		return "", nil
	}
	archive, digest, err := c.profile()
	if err != nil || digest == "" {
		return "", err
	}
	return digest, c.retainImmutable(execution, profilePath(digest), archive)
}

func (c *Coordinator) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return privatefs.UnlockClose(c.lock)
}
func (c *Coordinator) ready() error {
	if c.closed {
		return errors.New("session: coordinator closed")
	}
	return nil
}

func (c *Coordinator) lockSession(id string) (func(), error) {
	if !validUUID(id) {
		return nil, errors.New("session: invalid session ID")
	}
	c.mu.RLock()
	unlock := c.journals.Lock(id)
	if err := c.ready(); err != nil {
		unlock()
		c.mu.RUnlock()
		return nil, err
	}
	return func() { c.forget(id); unlock(); c.mu.RUnlock() }, nil
}

// remember records content an operation on execution wrote; the caller
// holds the content lock shared.
func (c *Coordinator) remember(execution, path string) {
	c.freshMu.Lock()
	defer c.freshMu.Unlock()
	if c.fresh == nil {
		c.fresh = map[string][]string{}
	}
	c.fresh[execution] = append(c.fresh[execution], path)
}

// forget drops what the ending operation on execution wrote: its journal now
// names what it keeps. It waits for a clean-up in progress, so a clean-up
// that read the journals before the save still sees the content as fresh.
func (c *Coordinator) forget(execution string) {
	c.freshMu.Lock()
	_, ok := c.fresh[execution]
	c.freshMu.Unlock()
	if !ok {
		// Only this operation, which holds the execution's lock, adds to it.
		return
	}
	c.content.RLock()
	defer c.content.RUnlock()
	c.freshMu.Lock()
	defer c.freshMu.Unlock()
	delete(c.fresh, execution)
}

func (c *Coordinator) save(r Record) error {
	if err := validateRecord(r); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if int64(len(data)) > maxJournalBytes {
		return errors.New("session: journal exceeds bound")
	}
	return privatefs.Replace(c.dir, r.ID+".json", data)
}
func readFile(p string, max int64) ([]byte, error) { return privatefs.ReadFile(p, max) }

// ErrJournalInvalid matches, with errors.Is, a load failure of a journal that
// was read but is not valid: it does not decode, has trailing data, names
// another execution or fails validation. A journal that could not be read
// (permission, I/O, not a regular file, over its bound) does not match. The
// error keeps its own message.
var ErrJournalInvalid = errors.New("session: journal is not valid")

// invalidJournal carries a journal's content failure: its message is the
// cause's, and it matches ErrJournalInvalid and the cause.
type invalidJournal struct{ cause error }

func (e invalidJournal) Error() string   { return e.cause.Error() }
func (e invalidJournal) Unwrap() []error { return []error{ErrJournalInvalid, e.cause} }

func (c *Coordinator) load(id string) (Record, error) {
	var r Record
	if !validUUID(id) {
		return r, errors.New("session: invalid session ID")
	}
	data, err := readFile(filepath.Join(c.dir, id+".json"), maxJournalBytes)
	if err != nil {
		return r, err
	}
	return ParseJournal(id, data)
}

// ParseJournal reads the journal of execution id. Its errors match ErrJournalInvalid.
func ParseJournal(id string, data []byte) (Record, error) {
	var r Record
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, invalidJournal{err}
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return r, invalidJournal{errors.New("session: trailing journal data")}
	}
	if r.ID != id {
		return r, invalidJournal{errors.New("session: journal identity mismatch")}
	}
	normalizeLegacyPhase(&r)
	if err := validateRecord(r); err != nil {
		return r, invalidJournal{err}
	}
	return r, nil
}

// commitCheckpoint retains a saved session. The conversation that it opens is the
// one its own summary names, which may be none.
func (c *Coordinator) commitCheckpoint(execution string, data []byte, kind harness.NativeKind, digest string) (Checkpoint, error) {
	meta, err := checkpoint.Inspect(data, checkpoint.MaxRoom)
	if err != nil {
		return Checkpoint{}, err
	}
	if meta.Harness != kind || meta.SHA256 != digest {
		return Checkpoint{}, errors.New("session: checkpoint identity/digest mismatch")
	}
	path := checkpointPath(meta.SHA256)
	if err = c.retainImmutable(execution, path, data); err != nil {
		return Checkpoint{}, err
	}
	return Checkpoint{Metadata: meta, Path: path}, nil
}

// retainWorkspace keeps a new execution's captured Git workspace input.
func (c *Coordinator) retainWorkspace(execution string, data []byte) (string, error) {
	if len(data) == 0 || int64(len(data)) > c.maxCheckpoint {
		return "", errors.New("session: workspace input exceeds bound")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	return digest, c.retainImmutable(execution, workspacePath(digest), data)
}

// retainImmutable writes content-addressed data once for the operation on
// execution, whose lock the caller holds; a retry must match it. The content
// counts as named until that operation ends, so clean-up never deletes it
// before the journal that names it is saved.
func (c *Coordinator) retainImmutable(execution, path string, data []byte) error {
	c.content.RLock()
	defer c.content.RUnlock()
	c.remember(execution, path)
	existing, err := readFile(filepath.Join(c.dir, path), c.maxCheckpoint)
	if err == nil && bytes.Equal(existing, data) {
		return nil
	}
	// The name is the data's digest, so anything else there is damaged.
	return privatefs.Replace(filepath.Join(c.dir, filepath.Dir(path)), filepath.Base(path), data)
}

// input reads what a launch restores: the committed checkpoint it names, or the
// execution's retained workspace for a first visit started from Git. Both are
// content-addressed and immutable, so a retry reads the same bytes even after
// later visits committed newer checkpoints.
func (c *Coordinator) input(r Record, l Launch) ([]byte, error) {
	path, digest := checkpointPath(l.CheckpointDigest), l.CheckpointDigest
	if digest == "" {
		path, digest = workspacePath(r.Workspace), r.Workspace
	}
	data, err := readFile(filepath.Join(c.dir, path), c.maxCheckpoint)
	if err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		err = errors.New("session: retained input changed")
	}
	return data, err
}
func (c *Coordinator) checkpointBytes(r Record) ([]byte, error) {
	data, err := readFile(filepath.Join(c.dir, r.Checkpoint.Path), c.maxCheckpoint)
	if err != nil {
		return nil, err
	}
	meta, err := checkpoint.Inspect(data, checkpoint.MaxRoom)
	if err != nil {
		return nil, err
	}
	if meta.SHA256 != r.Checkpoint.Metadata.SHA256 {
		return nil, errors.New("session: committed checkpoint changed")
	}
	return data, nil
}

// Checkpoint returns the execution's last committed checkpoint bytes.
func (c *Coordinator) Checkpoint(id string) ([]byte, error) {
	unlock, err := c.lockSession(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r, err := c.load(id)
	if err != nil {
		return nil, err
	}
	if !r.hasCheckpoint() {
		return nil, errors.New("session: execution has no committed checkpoint")
	}
	return c.checkpointBytes(r)
}

// Workspace returns the retained Git workspace an execution started from.
func (c *Coordinator) Workspace(id string) ([]byte, error) {
	unlock, err := c.lockSession(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r, err := c.load(id)
	if err != nil {
		return nil, err
	}
	if r.Workspace == "" {
		return nil, errors.New("session: execution retains no starting workspace")
	}
	data, err := readFile(filepath.Join(c.dir, workspacePath(r.Workspace)), c.maxCheckpoint)
	if err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) != r.Workspace {
		err = errors.New("session: retained input changed")
	}
	return data, err
}

// List returns the IDs of every retained execution journal.
func (c *Coordinator) List() ([]string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.ready(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok && validUUID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// Retained reports the executions and total bytes kept in the coordinator
// directory, including inputs and checkpoints, so an owner can bound storage.
// Operations on other executions may write while it sums; privatefs.Usage
// says what a concurrent replacement or removal contributes.
func (c *Coordinator) Retained() (executions int, size int64, err error) {
	ids, err := c.List()
	if err != nil {
		return 0, 0, err
	}
	size, err = privatefs.Usage(c.dir, nil)
	return len(ids), size, err
}
