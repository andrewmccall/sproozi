package docker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session"
)

// inputFile and keptFile match what a visit started from and what its stop kept.
var (
	inputFile = regexp.MustCompile(`^([0-9a-f]{64})\.input$`)
	keptFile  = regexp.MustCompile(`^out-[0-9a-f]{64}\.(checkpoint|workspace)$`)
)

// visitFiles is the directory's visit records by operation key: those that can
// be read, and the problem and text of each that can't.
type visitFiles struct {
	names   []string
	records map[string]placementRecord
	damaged map[string]error
	texts   map[string]string
}

func (p *Placement) visitFiles() (visitFiles, error) {
	v := visitFiles{records: map[string]placementRecord{}, damaged: map[string]error{}, texts: map[string]string{}}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return v, err
	}
	for _, entry := range entries {
		v.names = append(v.names, entry.Name())
		if !recordFile.MatchString(entry.Name()) {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), recordSuffix)
		data, err := p.read(entry.Name(), maxRecordBytes)
		if os.IsNotExist(err) {
			continue
		}
		var peek placementRecord
		if err == nil {
			err = json.Unmarshal(data, &peek)
		}
		if err == nil && operationKey(peek.Launch) != key {
			err = errors.New("docker placement record name does not match its launch")
		}
		if err == nil {
			peek, err = p.load(peek.Launch)
		}
		if err != nil {
			v.damaged[key] = fmt.Errorf("visit record %s can't be used, so it and its files stay: %w",
				filepath.Join(p.dir, entry.Name()), err)
			v.texts[key] = string(data)
			continue
		}
		v.records[key] = peek
	}
	return v, nil
}

// kept names the file that holds what r's stop kept, or is "".
func (r placementRecord) kept() string {
	switch {
	case r.CheckpointDigest != "":
		return "out-" + r.CheckpointDigest + ".checkpoint"
	case r.FilesDigest != "":
		return "out-" + r.FilesDigest + ".workspace"
	}
	return ""
}

// shared reports whether another visit may need the file that ended's stop kept:
// one whose stop runs and may have found it already there, but not have recorded
// it yet, or one whose record can't be used but names it.
func (v visitFiles) shared(ended placementRecord) bool {
	for _, r := range v.records {
		if r.Phase == phaseStopping && (ended.FilesDigest != "" && r.fresh() ||
			ended.CheckpointDigest != "" && r.thread() == ended.thread()) {
			return true
		}
	}
	digest := cmp.Or(ended.CheckpointDigest, ended.FilesDigest)
	for _, text := range v.texts {
		if digest != "" && strings.Contains(text, digest) {
			return true
		}
	}
	return false
}

// Prune deletes what the placement keeps of every visit that nothing can ask
// for again (ADR 0020): its containers and volume are removed, and closed says
// that its execution's journal no longer waits for it, which follows the durable
// storing of what its stop kept. The record goes last, so an interrupted prune
// is finished by the next. Files that no record names are what an interrupted
// preparation, stop or prune left, and go too.
//
// A record that can't be used stays with its files and is named in the error,
// and so is a visit closed can't answer for; neither keeps others from going.
func (p *Placement) Prune(closed func(session.Launch) (bool, error)) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if err := p.ready(); err != nil {
		return err
	}
	// closed reads the journal, whose owner may be waiting for this placement to
	// write, so it is asked before the directory is held. A closed visit never
	// opens again.
	before, err := p.visitFiles()
	if err != nil {
		return err
	}
	var problems []error
	ended := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(before.records)) {
		r := before.records[key]
		if !r.Removed {
			continue
		}
		ok, err := closed(r.Launch)
		if err != nil {
			problems = append(problems, fmt.Errorf("visit %s of execution %s stays: %w", r.Launch.AllocationID,
				r.Launch.ExecutionID, err))
		}
		ended[key] = ok && err == nil
	}
	p.storageMu.Lock()
	defer p.storageMu.Unlock()
	now, err := p.visitFiles()
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(now.damaged)) {
		problems = append(problems, now.damaged[key])
	}
	return errors.Join(append(problems, p.pruneFiles(now, ended))...)
}

// pruneFiles deletes the files of v's ended visits, and those no record names.
// The caller holds storageMu.
func (p *Placement) pruneFiles(v visitFiles, ended map[string]bool) error {
	var unlocks []func()
	defer func() {
		for _, unlock := range unlocks {
			unlock()
		}
	}()
	// idle takes a visit's lock, which an operation on it holds.
	idle := func(key string) bool {
		unlock, ok := p.journals.TryLock(key)
		if ok {
			unlocks = append(unlocks, unlock)
		}
		return ok
	}
	// Files that no record names are left alone while a stop runs, or a record
	// can't be used: either may be about to name one.
	unnamed := len(v.damaged) == 0
	needed, done := map[string]bool{}, map[string]bool{}
	for key, r := range v.records {
		unnamed = unnamed && r.Phase != phaseStopping
		if ended[key] && !v.shared(r) && idle(key) {
			done[key+".input"], done[r.kept()], done[key+recordSuffix] = true, true, true
		} else {
			needed[key+".input"], needed[r.kept()] = true, true
		}
	}
	var files, records []string
	for _, name := range v.names {
		input := inputFile.FindStringSubmatch(name)
		switch {
		case needed[name]:
		case done[name] && recordFile.MatchString(name):
			records = append(records, name)
		case done[name], unnamed && keptFile.MatchString(name),
			// A preparation, which holds the lock, writes its input before its record.
			input != nil && v.damaged[input[1]] == nil && idle(input[1]):
			files = append(files, name)
		}
	}
	// What can't be deleted, such as a directory with such a name, keeps its
	// record and nothing else.
	var problems []error
	stuck := map[string]bool{}
	remove := func(name string) {
		if err := os.Remove(filepath.Join(p.dir, name)); err != nil && !os.IsNotExist(err) {
			stuck[name] = true
			problems = append(problems, err)
		}
	}
	for _, name := range files {
		remove(name)
	}
	for _, name := range records {
		key := strings.TrimSuffix(name, recordSuffix)
		if !stuck[key+".input"] && !stuck[v.records[key].kept()] {
			remove(name)
		}
	}
	if len(files)+len(records) != 0 {
		problems = append(problems, privatefs.SyncDir(p.dir))
	}
	return errors.Join(problems...)
}

// EndVisits stops and removes every visit of an execution whose journal is lost,
// without capturing anything.
func (p *Placement) EndVisits(ctx context.Context, execution string) error {
	v, err := p.visitFiles()
	if err != nil {
		return err
	}
	for key, r := range v.records {
		if r.Launch.ExecutionID != execution || r.Removed {
			continue
		}
		if err = p.AbortPreparation(ctx, r.Launch); err != nil {
			return err
		}
		if r, err = p.load(r.Launch); err != nil {
			return err
		}
		if !r.ActualStopped {
			return fmt.Errorf("visit %s is not known to have stopped", key)
		}
	}
	for key, text := range v.texts {
		if strings.Contains(text, execution) {
			return v.damaged[key]
		}
	}
	return nil
}

// Runs reports whether an execution has a visit here that isn't known to have stopped.
func (p *Placement) Runs(execution string) bool {
	v, err := p.visitFiles()
	if err != nil {
		return false
	}
	for _, r := range v.records {
		if r.Launch.ExecutionID == execution && !r.ActualStopped && !r.Removed {
			return true
		}
	}
	return false
}

// CloseRemote makes the gateway refuse an execution's remote control, going by
// this placement's own records. found reports that the execution has, or may
// have, a visit here that isn't known to have stopped.
func (p *Placement) CloseRemote(ctx context.Context, execution string) (found bool, err error) {
	v, err := p.visitFiles()
	if err != nil {
		return false, err
	}
	for _, r := range v.records {
		if r.Launch.ExecutionID != execution || r.ActualStopped || r.Removed {
			continue
		}
		i, err := p.incarnation(r)
		if err == nil {
			_, err = p.Remote(ctx, r.Launch, i, false)
		}
		return true, err
	}
	for key, text := range v.texts {
		if strings.Contains(text, execution) {
			return true, v.damaged[key]
		}
	}
	return false, nil
}
