package workspace

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// tree is a working tree that is read. An error about one path in it is that path's: a
// stopped visit's save leaves the path out and names it.
type tree struct {
	root string
	// fenced: its writers have ended for good, so a file that its owner may not read can
	// be made readable.
	fenced bool
	// fault, in tests, is asked before each access, which fails with what it returns.
	fault func(op, path string) error
}

// The kinds of access that fault is asked about.
const (
	opLstat   = "lstat"
	opOpen    = "open"
	opRead    = "read"
	opReadDir = "readdir"
)

func (t tree) check(op, path string) error {
	if t.fault == nil {
		return nil
	}
	return t.fault(op, path)
}

func (t tree) lstat(path string) (os.FileInfo, error) {
	if err := t.check(opLstat, path); err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

// open opens a regular file that entry accepted.
func (t tree) open(path string) (io.ReadCloser, os.FileInfo, error) {
	if err := t.check(opOpen, path); err != nil {
		return nil, nil, err
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrPermission) && t.fenced {
		// The helper runs as the agent's user, whose file it is.
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode().IsRegular() && os.Chmod(path, OwnMode(info)|0o400) == nil {
			file, err = os.Open(path)
			err = errors.Join(err, os.Chmod(path, OwnMode(info)))
		}
	}
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return faulty{file, t, path}, info, nil
}

// faulty is a file whose reading fault can fail.
type faulty struct {
	*os.File
	tree tree
	path string
}

func (f faulty) Read(data []byte) (int, error) {
	if err := f.tree.check(opRead, f.path); err != nil {
		return 0, err
	}
	return f.File.Read(data)
}

// readable finds out whether the file at path can be read, with whole to its end.
func (t tree) readable(ctx context.Context, path string, whole bool) error {
	file, _, err := t.open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if whole {
		_, err = io.Copy(io.Discard, untilDone{ctx, file})
	}
	return err
}

// untilDone is a reader that ends with ctx.
type untilDone struct {
	ctx context.Context
	io.Reader
}

func (u untilDone) Read(data []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.Reader.Read(data)
}

// OpenDirectories lets the owner of the directories below root list them, which an agent's
// commands can have forbidden, and returns those that can't be listed all the same. Git
// itself passes over such a one without an error. With look it only finds them. restore
// gives the directories their modes back, so that a stop that fails changes nothing.
func OpenDirectories(ctx context.Context, root string, look bool) (closed []string, restore func()) {
	closed, _, restore = tree{root: root, fenced: !look}.openDirectories(ctx)
	return closed, restore
}

// openDirectories is OpenDirectories, and also names the directories it opened by
// their modes, which a restore doesn't give back.
func (t tree) openDirectories(ctx context.Context) (closed []string, modes map[string]fs.FileMode, restore func()) {
	opened := map[string]fs.FileMode{}
	restore = outstanding.add(func() {
		// The deepest first, so that each is still reached.
		names := slices.Sorted(maps.Keys(opened))
		slices.Reverse(names)
		for _, name := range names {
			_ = os.Chmod(name, opened[name])
		}
	})
	_ = filepath.WalkDir(t.root, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return fs.SkipAll
		case entry == nil || !entry.IsDir():
			return nil
		}
		if err == nil {
			err = t.check(opReadDir, path)
		}
		if info, infoErr := entry.Info(); err == nil && infoErr == nil && info.Mode().Perm()&0o700 != 0o700 {
			if !t.fenced {
				// The save can, or finds out that it can't.
				return fs.SkipDir
			}
			if os.Chmod(path, OwnMode(info)|0o700) == nil {
				opened[path] = OwnMode(info)
				if relative, relErr := filepath.Rel(t.root, path); relErr == nil {
					if modes == nil {
						modes = map[string]fs.FileMode{}
					}
					modes[filepath.ToSlash(relative)] = OwnMode(info)
				}
			}
		}
		if err == nil {
			return nil
		}
		if relative, relErr := filepath.Rel(t.root, path); relErr == nil {
			closed = append(closed, filepath.ToSlash(relative))
		}
		return fs.SkipDir
	})
	return closed, modes, restore
}

// small reads a regular file of at most limit bytes, or nothing where there is none.
func (t tree) small(name string, limit int64, tooLarge string) (string, error) {
	info, err := t.entry(name)
	if err != nil || info == nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", &refusal{name, reasonSpecial}
	}
	if info.Size() > limit {
		return "", &refusal{name, tooLarge}
	}
	file, _, err := t.open(filepath.Join(t.root, filepath.FromSlash(name)))
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	var text strings.Builder
	_, err = io.Copy(&text, io.LimitReader(file, limit))
	return text.String(), err
}

// OwnMode is the mode that a file's owner sets: with setuid, setgid and sticky, which
// a mode given back keeps.
func OwnMode(info fs.FileInfo) fs.FileMode {
	return info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
}

// outstanding holds what puts back the modes of directories that are still open, so
// that a process which ends at once still gives them back (PutBackModes).
var outstanding = &openModes{put: map[int]func(){}}

type openModes struct {
	mu   sync.Mutex
	next int
	put  map[int]func()
}

// add keeps put until it has run, and returns what runs it once.
func (o *openModes) add(put func()) func() {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := o.next
	o.next++
	o.put[id] = put
	return func() {
		o.mu.Lock()
		put, ok := o.put[id]
		delete(o.put, id)
		o.mu.Unlock()
		if ok {
			put()
		}
	}
}

// PutBackModes gives every directory that a save opened, and hasn't closed yet, its
// mode back. A process that has to end before its save ends calls it first.
func PutBackModes() {
	outstanding.mu.Lock()
	put := slices.Collect(maps.Values(outstanding.put))
	clear(outstanding.put)
	outstanding.mu.Unlock()
	for _, p := range put {
		p()
	}
}
