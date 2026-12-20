// Package privatefs protects host-only state owned by the current user.
// Domain owners retain their record formats, bounds and lock lifetimes. This
// package never repairs permissions on an existing path.
package privatefs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/andrewmccall/sproozi/internal/privatefs/internal/durability"
)

// ErrLocked reports that Lock found the lock held, normally by another process
// that owns the same directory.
var ErrLocked = errors.New("privatefs: lock held by another process")

// lockedError keeps the platform error for diagnosis while matching ErrLocked.
type lockedError struct{ err error }

func (e lockedError) Error() string   { return ErrLocked.Error() + ": " + e.err.Error() }
func (e lockedError) Unwrap() []error { return []error{ErrLocked, e.err} }

// ReadFile opens and validates the same file handle before reading bounded data.
func ReadFile(path string, max int64) ([]byte, error) {
	if max <= 0 || max == int64(^uint64(0)>>1) {
		return nil, errors.New("privatefs: invalid read bound")
	}
	f, err := openFile(path, false)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errors.New("privatefs: file exceeds bound")
	}
	return data, nil
}

// Size opens and validates a private file, so it fails where ReadFile would, and
// returns its size.
func Size(path string) (int64, error) {
	f, err := openFile(path, false)
	if err != nil {
		return 0, err
	}
	info, err := f.Stat()
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Replace flushes a private temporary file, then replaces a private regular file
// in the same directory. Successful return includes the platform durability
// operation. It does not establish hardware power-loss guarantees. In a test
// binary that called privatefstest.SkipSync it skips the file and directory
// syncs and nothing else. The temporary file sits in dir, is named .pending-
// followed by 32 lowercase hexadecimal digits, so it never ends in a record's
// suffix, and is private from creation; Replace removes it unless it was
// renamed over the target, but a crash can leave it behind.
func Replace(dir, leaf string, data []byte) error {
	if !validLeaf(leaf) {
		return errors.New("privatefs: ordinary filename required")
	}
	if err := Check(dir, true); err != nil {
		return err
	}
	target := filepath.Join(dir, leaf)
	if err := Check(target, false); err != nil && !os.IsNotExist(err) {
		return err
	}
	var f *os.File
	var err error
	for range 10 {
		name, e := randomName(".pending-")
		if e != nil {
			return e
		}
		f, err = createFile(filepath.Join(dir, name))
		if !os.IsExist(err) {
			break
		}
	}
	if err != nil {
		return err
	}
	temp := f.Name()
	defer func() { _ = os.Remove(temp) }()
	_, err = f.Write(data)
	if err == nil && !durability.Skipped() {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return replaceFile(temp, target, dir)
}

// TempDir creates a directory with private permissions at creation. Its parent
// may be the shared OS temporary directory. Existing objects are never reused.
func TempDir(parent, prefix string) (string, error) {
	if parent == "" {
		parent = os.TempDir()
	}
	if strings.ContainsAny(prefix, `/\:`) {
		return "", errors.New("privatefs: invalid temporary prefix")
	}
	for range 10 {
		name, err := randomName(prefix)
		if err != nil {
			return "", err
		}
		path := filepath.Join(parent, name)
		if err = mkdir(path); os.IsExist(err) {
			continue
		} else if err != nil {
			return "", err
		}
		if err = Check(path, true); err != nil {
			_ = os.Remove(path)
			return "", err
		}
		return path, nil
	}
	return "", errors.New("privatefs: temporary name collision")
}

func randomName(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func validLeaf(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\:\x00") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

// UnsafePathError reports a path that is not owned by the current user, is
// accessible to others, or is not an ordinary file or directory.
type UnsafePathError struct{ Path string }

func (e *UnsafePathError) Error() string {
	return "privatefs: path must be owned, private and ordinary: " + e.Path
}

func unsafePath(path string) error { return &UnsafePathError{Path: path} }
