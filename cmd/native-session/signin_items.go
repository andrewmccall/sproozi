package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// maxItemBytes bounds a sign-in item in the login store.
const maxItemBytes = 64 << 10

// sharedItem keeps an account's record, one of a harness's SignInItems, the
// same in the sessions of a login (ADR 0049). It changes only under the lock of the login file, in
// the same pass, so an account's record never joins another credential.
type sharedItem struct {
	harness.SignInItem
	stored, native string
	// started is set once the harness's launch got what the store held.
	started bool
	// seen is the harness's value at the last pass, and adopted the last one
	// copied in from the store.
	seen, adopted []byte
	// missing counts consecutive passes without a value: the harness clears
	// its record for a moment while it signs in.
	missing int
	// unsure: another session replaced the credential, so the harness's record
	// may describe another account. It is not shared until it is replaced.
	unsure bool
	// problem is why the last pass failed, as logged.
	problem string
}

// storedItem is an item as the store keeps it.
type storedItem struct {
	// Credential is the digest of the login an account's record belongs to.
	// One with another digest is out of date, as after a sign-in by a session
	// that doesn't know the item.
	Credential string          `json:"credential"`
	Value      json.RawMessage `json:"value"`
}

func sharedItems(c config, h harness.Harness) []*sharedItem {
	items := make([]*sharedItem, 0, len(h.SignInItems))
	for _, item := range h.SignInItems {
		if item.File == "" {
			continue
		}
		items = append(items, &sharedItem{SignInItem: item, stored: filepath.Join(c.SignInDirectory, item.Store),
			native: filepath.Join(harness.NativeSessionRoot, h.NativeDirectory, item.File)})
	}
	return items
}

// shareItems passes the items either way, once the login itself is the same
// on both sides. replaced reports that the pass copied another session's
// login in. An item that fails is logged and left out: it never holds up the
// login or a launch. The caller holds l.mu and the store's lock.
func (l *loginSync) shareItems(ctx context.Context, replaced bool) {
	if !l.sharing {
		return
	}
	for _, item := range l.items {
		problem := ""
		if err := l.shareItem(ctx, item, replaced); err != nil {
			problem = err.Error()
		}
		if problem != "" && problem != item.problem {
			l.diagnose("Skipped sharing %s with the login's other sessions: %s", item.Store, problem)
		}
		item.problem = problem
	}
}

func (l *loginSync) shareItem(ctx context.Context, item *sharedItem, replaced bool) error {
	if err := givenUp(ctx, "sharing "+filepath.Base(item.native)); err != nil {
		return err
	}
	document, _, err := readNativeFile(filepath.Dir(item.native), filepath.Base(item.native), maxSignInBytes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	value := item.value(document)
	// The harness writes its login before the record of its account. Both
	// were read together only if the login is still the same.
	if login, err := readLogin(l.native); err != nil {
		return err
	} else if now, _ := l.signIn(login); !bytes.Equal(now, l.agreed) {
		return nil
	}
	if err = givenUp(ctx, "opening "+filepath.Base(item.stored)); err != nil {
		return err
	}
	store, writable, err := openItem(item.stored)
	if err != nil || store == nil {
		return err
	}
	defer func() { _ = store.Close() }()
	data, err := io.ReadAll(io.LimitReader(store, maxItemBytes))
	if err != nil {
		return err
	}
	if l.agreed == nil {
		return item.signedOut(ctx, store, writable && len(data) != 0, document, replaced)
	}
	held := item.held(data, l.agreed)
	if item.adopts(held, value, replaced) {
		if document, err = item.with(document, held); err != nil {
			return err
		}
		if err = givenUp(ctx, "writing "+filepath.Base(item.native)); err != nil {
			return err
		}
		if err = writeLogin(item.native, document); err != nil {
			return err
		}
		value, item.adopted, item.unsure = held, held, false
	}
	item.started = true
	changed := !bytes.Equal(value, held) && !bytes.Equal(value, item.seen)
	if writable && value != nil && !item.unsure && (held == nil || changed) {
		encoded, err := json.Marshal(storedItem{Credential: loginDigest(l.agreed), Value: value})
		if err = errors.Join(err, writeStore(ctx, store, encoded)); err != nil {
			return err
		}
	}
	item.seen = value
	return nil
}

// adopts decides whether the harness takes the store's value held. A launch
// always does. A running harness does only when it has none, or one that may
// be another account's.
func (i *sharedItem) adopts(held, value []byte, replaced bool) bool {
	i.unsure = value != nil && (i.unsure || replaced) && !bytes.Equal(value, held)
	if value == nil {
		i.missing++
	} else {
		i.missing = 0
	}
	switch {
	case held == nil || bytes.Equal(value, held):
		return false
	case !i.started:
		return true
	}
	// A record the harness dropped again is not given back.
	return i.unsure || i.missing >= signOutSyncs && !bytes.Equal(held, i.adopted)
}

// signedOut removes an account's record with its login: from the store, when
// stored, and from the harness when another session signed out.
func (i *sharedItem) signedOut(ctx context.Context, store storeFile, stored bool, document []byte,
	replaced bool) error {
	i.seen, i.adopted, i.unsure, i.missing, i.started = nil, nil, false, 0, true
	var err error
	if stored {
		err = writeStore(ctx, store, nil)
	}
	if replaced && i.value(document) != nil {
		without, failed := i.with(document, nil)
		if failed == nil {
			failed = givenUp(ctx, "writing "+filepath.Base(i.native))
		}
		if failed == nil {
			failed = writeLogin(i.native, without)
		}
		err = errors.Join(err, failed)
	}
	return err
}

// value is the item in the harness's file document, as Clean passes it, or
// nil.
func (i *sharedItem) value(document []byte) []byte {
	var members map[string]json.RawMessage
	if json.Unmarshal(document, &members) != nil {
		return nil
	}
	return i.Clean(members[i.Member])
}

// with is the harness's file document holding value in place of its own, or
// without it for nil. Every other member stays as it is.
func (i *sharedItem) with(document, value []byte) ([]byte, error) {
	members := map[string]json.RawMessage{}
	if len(document) != 0 {
		if err := json.Unmarshal(document, &members); err != nil {
			return nil, fmt.Errorf("%s is not a whole file", filepath.Base(i.native))
		}
	}
	delete(members, i.Member)
	if value != nil {
		members[i.Member] = value
	}
	return json.MarshalIndent(members, "", "  ")
}

// held is the value in the store's data that a harness signed in with login
// may take, or nil: any session of the login can write the store.
func (i *sharedItem) held(data, login []byte) []byte {
	var stored storedItem
	if json.Unmarshal(data, &stored) != nil || stored.Credential != loginDigest(login) {
		return nil
	}
	return i.Clean(stored.Value)
}

func loginDigest(login []byte) string {
	sum := sha256.Sum256(login)
	return hex.EncodeToString(sum[:])
}

// openItem opens an item in the login store, creating it where this
// supervisor may. nil is a store without it, such as one an older helper
// prepared or a Secret. It takes no lock of its own: the login file's covers
// it, and a session that held another could only stop its own items. One grown
// past its bound is emptied.
func openItem(name string) (*os.File, bool, error) {
	if err := storeInside(name); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NONBLOCK, 0o600)
	writable := err == nil
	if errors.Is(err, syscall.EROFS) || errors.Is(err, fs.ErrPermission) {
		f, err = os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", filepath.Base(name))
	}
	if err == nil && info.Size() > maxItemBytes {
		err = fmt.Errorf("%s held %d bytes, over its bound of %d", filepath.Base(name), info.Size(), maxItemBytes)
		if writable {
			err = errors.Join(err, f.Truncate(0))
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, false, err
	}
	return f, writable, nil
}
