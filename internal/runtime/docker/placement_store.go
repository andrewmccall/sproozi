package docker

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session"
)

// recordVersion 2 keeps Launch exactly as prepared and records a first visit's
// bound native thread in Thread. Version 1 records rewrote Launch.ThreadID.
const recordVersion = 2
const maxRecordBytes = int64(1 << 20)

// recordSuffix ends the name of a visit's record, after its operation key.
const recordSuffix = ".json"

type placementRecord struct {
	Version      int            `json:"version"`
	ConfigDigest string         `json:"configDigest"`
	Launch       session.Launch `json:"launch"`
	// Thread is the native thread the visit's own stop or exit reported,
	// when Launch.ThreadID doesn't name it: a first visit's, or the one the
	// person moved to with a command such as /clear.
	Thread      string      `json:"thread,omitempty"`
	InputDigest string      `json:"inputDigest"`
	Execution   string      `json:"execution"`
	Phase       dockerPhase `json:"phase"`
	// Daemon is the identity of the Docker that runs the visit, from before its
	// first container. Records before 0.4.0 have none.
	Daemon                string  `json:"daemon,omitempty"`
	Volume                *Volume `json:"volume,omitempty"`
	Agent, Helper, Anchor *Instance
	// Holder holds the volume while the agent is stopped and the helper saves.
	Holder *Instance `json:"holder,omitempty"`
	// Adopting records a helper that replaced one which ended and has not yet taken
	// over the restore: every stop names it again until it has.
	Adopting      bool `json:"adopting,omitempty"`
	ActualStopped bool `json:"actualStopped"`
	NativeQuiet   bool `json:"nativeQuiet,omitempty"`
	// Turnless records that the supervisor stopped a visit with no
	// native conversation to keep.
	Turnless bool `json:"turnless,omitempty"`
	// Exited records a harness that exited on its own before the stop.
	Exited *session.Exit `json:"exited,omitempty"`
	// Open is what the supervisor reported, with the exit, of the conversation
	// that was open. One that the exit did not name counts as lost.
	Open harness.NativeOpen `json:"open,omitempty"`
	// Kept is what the stop kept, once decided.
	Kept             session.Kept     `json:"kept,omitempty"`
	Receipt          *session.Receipt `json:"receipt,omitempty"`
	CheckpointDigest string           `json:"checkpointDigest,omitempty"`
	// Removing is saved after the placement confirmed every recorded container
	// stopped and before it removes any of them. From then on an absent
	// container is one this placement removed, not missing writer evidence.
	Removing bool `json:"removing,omitempty"`
	// FilesDigest is what builds after v0.3.2 and before 0.4.0 wrote for a first visit
	// with no chat to keep: the out-*.workspace file it left. It is read so that such a
	// record stays usable, and its file is kept while the record is.
	FilesDigest string `json:"filesDigest,omitempty"`
	// Removed records that the containers and workspace volume are gone.
	Removed bool `json:"removed,omitempty"`
}

type Placement struct {
	mu        sync.RWMutex
	journals  session.JournalLocks
	storageMu sync.Mutex
	dir       string
	lock      *os.File
	closed    bool
	engine    *Engine
	config    PlacementConfig
	digest    string
	authority Authority
	// now is the clock deadlines are checked against.
	now func() time.Time
	// log, when set, receives a line for each stop that discards what its
	// visit's harness did (ADR 0083). It is not part of the configuration
	// the records are prepared under.
	log io.Writer
}

// SetLog sends the placement's log lines to w.
func (p *Placement) SetLog(w io.Writer) { p.log = w }

// logf writes one line to the placement's log.
func (p *Placement) logf(format string, args ...any) {
	if p.log != nil {
		_, _ = fmt.Fprintf(p.log, format+"\n", args...)
	}
}

// placementConfigFile holds the settings a placement's records were prepared under.
const placementConfigFile = "config.json"

func OpenPlacement(dir string, engine *Engine, cfg PlacementConfig, authority Authority) (*Placement, error) {
	if engine == nil || authority == nil {
		return nil, errors.New("docker placement requires engine and trusted authority")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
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
	lock, err := privatefs.Lock(filepath.Join(dir, "owner.lock"))
	if err != nil {
		return nil, fmt.Errorf("docker placement directory already owned: %w", err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	p := &Placement{dir: dir, lock: lock, engine: engine, config: cfg, authority: authority, now: time.Now, digest: fmt.Sprintf("%x", sha256.Sum256(encoded))}
	existing, err := p.read(placementConfigFile, maxRecordBytes)
	if os.IsNotExist(err) {
		err = p.write(placementConfigFile, encoded)
	} else if err == nil {
		err = p.adopt(existing, encoded)
	}
	if err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

// storageLimitsFile holds the storageLimits last in effect, when they are not
// those of placementConfigFile. It is no execution record, so it has no .json.
const storageLimitsFile = "storage-limits"

// storageLimits are the settings that say only how much is stored. No container
// was made with either, so live executions go on when they change.
type storageLimits struct {
	MaxCheckpointBytes int64
	RetainedBytes      int64
}

// with is the encoded settings of cfg under these limits.
func (l storageLimits) with(cfg PlacementConfig) ([]byte, error) {
	cfg.MaxCheckpointBytes, cfg.RetainedBytes = l.MaxCheckpointBytes, l.RetainedBytes
	return json.Marshal(cfg)
}

// adopt opens the placement with the encoded settings, although its records
// were prepared under the existing ones, when they differ only in storageLimits
// and the checkpoint limit is no lower than the last one in effect: a lower one
// could not read every checkpoint. The records stay bound to the existing
// settings. Any other change is reconfigure's to decide.
func (p *Placement) adopt(existing, encoded []byte) error {
	var before PlacementConfig
	if err := json.Unmarshal(existing, &before); err != nil {
		return p.reconfigure(existing, encoded)
	}
	first := storageLimits{before.MaxCheckpointBytes, before.RetainedBytes}
	last, next := first, storageLimits{p.config.MaxCheckpointBytes, p.config.RetainedBytes}
	data, err := p.read(storageLimitsFile, maxRecordBytes)
	if err == nil {
		err = json.Unmarshal(data, &last)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		path := filepath.Join(p.dir, storageLimitsFile)
		return fmt.Errorf("%s, which holds the storage limits last in effect, can't be read (%w); restore it from a backup, "+
			"or delete it and set local.maxCheckpointBytes in config.json no lower than it has been since the sessions "+
			"on this machine were made, then start the service again", path, err)
	}
	latest, err := last.with(before)
	if err != nil {
		return err
	}
	bound, err := first.with(p.config)
	if err != nil {
		return err
	}
	if !bytes.Equal(bound, existing) || next.MaxCheckpointBytes < last.MaxCheckpointBytes {
		return p.reconfigure(latest, encoded)
	}
	p.digest = fmt.Sprintf("%x", sha256.Sum256(existing))
	if next == last {
		return nil
	}
	if data, err = json.Marshal(next); err != nil {
		return err
	}
	return p.write(storageLimitsFile, data)
}

// reconfigure accepts changed settings only while no live execution record
// exists. Every record carries the digest of the settings it was prepared
// under, so changing them would strand a live execution. A removed one has no containers or workspace left to strand.
func (p *Placement) reconfigure(existing, encoded []byte) error {
	changed := changedSettings(existing, encoded)
	records, err := LiveRecords(p.dir)
	if err != nil {
		return err
	}
	if records == 0 {
		if err = p.write(placementConfigFile, encoded); err != nil {
			return err
		}
		if err = os.Remove(filepath.Join(p.dir, storageLimitsFile)); os.IsNotExist(err) {
			return nil
		}
		return err
	}
	noun := "execution records in %s were"
	if records == 1 {
		noun = "execution record in %s was"
	}
	return fmt.Errorf("local placement settings changed (%s), but %d "+noun+" prepared "+
		"under the earlier values; set them back, or remove those sessions first (\"sproozi cancel\" a running "+
		"one, then \"sproozi rm\")", strings.Join(changed, ", "), records, p.dir)
}

// LiveRecords counts the execution records in a placement's directory that do
// not say their containers and workspace are removed; while there are any, the
// placement refuses changed settings. A missing directory has none. A record
// that cannot be read counts.
func LiveRecords(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	records := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != recordSuffix || entry.Name() == placementConfigFile {
			continue
		}
		var peek struct {
			Removed bool `json:"removed"`
		}
		data, err := privatefs.ReadFile(filepath.Join(dir, entry.Name()), maxRecordBytes)
		if err != nil || json.Unmarshal(data, &peek) != nil || !peek.Removed {
			records++
		}
	}
	return records, nil
}

// changedSettings names, as local.* settings, the fields that differ between
// two encoded PlacementConfig values, with the earlier and new values where short.
func changedSettings(existing, encoded []byte) []string {
	var before, after map[string]json.RawMessage
	if json.Unmarshal(existing, &before) != nil || json.Unmarshal(encoded, &after) != nil {
		return []string{"unreadable config.json"}
	}
	var changed []string
	t := reflect.TypeFor[PlacementConfig]()
	for field := range t.Fields() {
		name := field.Name
		if bytes.Equal(before[name], after[name]) {
			continue
		}
		setting := "local." + strings.ToLower(name[:1]) + name[1:]
		if len(before[name]) <= 80 && len(after[name]) <= 80 {
			setting += fmt.Sprintf(" %s -> %s", cmp.Or(string(before[name]), "unset"), after[name])
		}
		changed = append(changed, setting)
	}
	return changed
}

func (p *Placement) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return privatefs.UnlockClose(p.lock)
}
func (p *Placement) ready() error {
	if p.closed {
		return errors.New("docker placement closed")
	}
	return nil
}

func (p *Placement) lockOperation(l session.Launch) (func(), error) {
	p.mu.RLock()
	unlock := p.journals.Lock(operationKey(l))
	if err := p.ready(); err != nil {
		unlock()
		p.mu.RUnlock()
		return nil, err
	}
	return func() { unlock(); p.mu.RUnlock() }, nil
}

// tryLockOperation is lockOperation without waiting: ok is false when another
// operation holds the visit.
func (p *Placement) tryLockOperation(l session.Launch) (func(), bool, error) {
	p.mu.RLock()
	unlock, ok := p.journals.TryLock(operationKey(l))
	if !ok {
		p.mu.RUnlock()
		return nil, false, nil
	}
	if err := p.ready(); err != nil {
		unlock()
		p.mu.RUnlock()
		return nil, false, err
	}
	return func() { unlock(); p.mu.RUnlock() }, true, nil
}

func operationKey(l session.Launch) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(l.ExecutionID+"\x00"+l.OperationID)))
}
func (p *Placement) read(name string, limit int64) ([]byte, error) {
	return privatefs.ReadFile(filepath.Join(p.dir, name), limit)
}
func (p *Placement) write(name string, data []byte) error {
	p.storageMu.Lock()
	defer p.storageMu.Unlock()
	return p.writeUnlocked(name, data)
}

func (p *Placement) writeUnlocked(name string, data []byte) error {
	return privatefs.Replace(p.dir, name, data)
}
func (p *Placement) load(l session.Launch) (placementRecord, error) {
	var r placementRecord
	data, err := p.read(operationKey(l)+recordSuffix, maxRecordBytes)
	if err != nil {
		return r, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&r); err != nil {
		return r, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return r, errors.New("docker placement has trailing journal data")
	}
	// A removed visit only answers from its record, such as the stop evidence a
	// certificate rotation waits for, so the settings may have changed since.
	if r.Version != recordVersion || r.ConfigDigest != p.digest && !r.Removed || r.Execution != "spz-"+operationKey(l)[:32] || !session.SameLaunch(r.Launch, l) {
		return r, errors.New("docker placement immutable intent conflict")
	}
	return r, validateRecord(r)
}
func (p *Placement) save(r placementRecord) error {
	if err := validateRecord(r); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if int64(len(data)) > maxRecordBytes {
		return errors.New("docker placement record exceeds limit")
	}
	return p.write(operationKey(r.Launch)+recordSuffix, data)
}

// name is that of the container with this role in the execution.
func (r placementRecord) name(role string) string { return r.Execution + "-" + role }

// fresh reports a first visit started from a Git workspace rather than a checkpoint.
func (r placementRecord) fresh() bool { return r.Launch.CheckpointDigest == "" }

// thread is the native thread the visit runs, once known.
func (r placementRecord) thread() string { return cmp.Or(r.Thread, r.Launch.ThreadID) }

// retain keeps what a visit starts from, or with stopped what its stop saved. A
// stop is never refused for room, because its harness has ended: the placement
// can exceed its limit by what was running.
func (p *Placement) retain(name string, data []byte, stopped bool) error {
	p.storageMu.Lock()
	defer p.storageMu.Unlock()
	existing, err := p.read(name, p.config.MaxCheckpointBytes)
	if err == nil {
		if !bytes.Equal(existing, data) {
			return errors.New("docker immutable artifact changed")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if !stopped {
		if err = p.room(int64(len(data))); err != nil {
			return err
		}
	}
	return p.writeUnlocked(name, data)
}

// RoomFor refuses, as a *session.StartRefused, a visit whose input has size
// bytes when the placement keeps too much to prepare it, so its owner can ask
// before it creates anything. Prepare asks again.
func (p *Placement) RoomFor(size int64) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if err := p.ready(); err != nil {
		return err
	}
	p.storageMu.Lock()
	defer p.storageMu.Unlock()
	return p.room(size)
}

// room is RoomFor for a caller that holds storageMu.
func (p *Placement) room(size int64) error {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return err
	}
	total, records := size, 0
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			// Not the placement's; Prune names one that is in the way.
			continue
		}
		total += info.Size()
		if filepath.Ext(entry.Name()) == recordSuffix {
			records++
		}
	}
	if total > p.config.RetainedBytes {
		return &session.StartRefused{Here: true, Reason: fmt.Sprintf("the sessions kept on this machine would take %.1f MiB, but "+
			"local.retainedBytes is %.1f MiB; remove sessions you no longer need with \"sproozi rm\", or raise it in "+
			"config.json, then run sproozi service stop --leave-running and sproozi service start",
			float64(total)/(1<<20), float64(p.config.RetainedBytes)/(1<<20))}
	}
	if records > 1000 {
		return &session.StartRefused{Here: true, Reason: "this machine keeps as many visits as it can; remove sessions you no " +
			"longer need with \"sproozi rm\""}
	}
	return nil
}
