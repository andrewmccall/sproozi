package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// startingAgainst is a session's login sync after its first sync against
// a store holding stored, and that first sync's error.
func startingAgainst(t *testing.T, stored []byte) (*loginSync, *lockedBuffer, error) {
	t.Helper()
	store := testutil.PrivateDir(t)
	if err := os.WriteFile(filepath.Join(store, "auth.json"), stored, 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostics := &lockedBuffer{}
	l := &loginSync{stored: filepath.Join(store, "auth.json"),
		native:   filepath.Join(testutil.PrivateDir(t), "auth.json"),
		interval: quietInterval, quit: make(chan struct{}), stopped: make(chan struct{}),
		diagnostics: diagnostics, wait: unreachedSaveWait}
	err := l.begin()
	t.Cleanup(l.end)
	return l, diagnostics, err
}

// paddedLogin is a whole login of exactly size bytes.
func paddedLogin(size int) []byte {
	const head, tail = `{"refresh":"`, `"}`
	return []byte(head + strings.Repeat("r", size-len(head)-len(tail)) + tail)
}

// A store a harness grew past its bound no longer fails the next session's
// start: the session starts signed out, says why once, and the store is
// emptied at once, so the space does not outlive the session that used it.
// The harness's next sign-in is shared as before.
func TestOversizedStoreStartsSignedOutAndIsReclaimed(t *testing.T) {
	l, diagnostics, err := startingAgainst(t, paddedLogin(maxSignInBytes+1))
	if err != nil {
		t.Fatalf("an oversized store failed the session's start: %v", err)
	}
	if got := content(t, l.native); got != missing {
		t.Fatalf("the session started with %d bytes of sign-in", len(got))
	}
	if info, err := os.Stat(l.stored); err != nil || info.Size() > 1 {
		t.Fatalf("the oversized store was kept: %v %v", info.Size(), err)
	}
	if log := diagnostics.String(); strings.Count(log, "Started the harness without a sign-in") != 1 ||
		!strings.Contains(log, l.stored) {
		t.Fatalf("the reason was not logged once, naming the store: %q", log)
	}
	l.settled()
	write(t, l.native, refreshedR3)
	syncAll(t, l)
	if got := content(t, l.stored); got != refreshedR3 {
		t.Fatalf("the next sign-in did not reach the store: %q", got)
	}
}

// A store exactly at the bound is a login like any other.
func TestStoreAtItsBoundIsALogin(t *testing.T) {
	stored := paddedLogin(maxSignInBytes)
	l, _, err := startingAgainst(t, stored)
	if err != nil {
		t.Fatal(err)
	}
	if got := content(t, l.native); got != string(stored) {
		t.Fatalf("the session started without the store's %d-byte login", len(stored))
	}
}

// A store that is not a regular file is refused without failing the
// session's start: it starts signed out.
func TestUnboundedStoreStartsSignedOut(t *testing.T) {
	store := testutil.PrivateDir(t)
	if err := os.Mkdir(filepath.Join(store, "auth.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	l := &loginSync{stored: filepath.Join(store, "auth.json"), native: filepath.Join(testutil.PrivateDir(t), "auth.json"),
		diagnostics: &lockedBuffer{}, wait: unreachedSaveWait}
	if err := l.begin(); err != nil {
		t.Fatalf("a store that is not a regular file failed the session's start: %v", err)
	}
	if got := content(t, l.native); got != missing {
		t.Fatalf("the session started with %q", got)
	}
}

// An oversized store this supervisor cannot empty, because it may only read
// it or because emptying it fails, still starts the session signed out.
func TestOversizedStoreThatCannotBeEmptiedStillStartsSignedOut(t *testing.T) {
	store := testutil.PrivateDir(t)
	name := filepath.Join(store, "auth.json")
	oversized := paddedLogin(maxSignInBytes + 1)
	if err := os.WriteFile(name, oversized, 0o400); err != nil {
		t.Fatal(err)
	}
	l := &loginSync{stored: name, native: filepath.Join(testutil.PrivateDir(t), "auth.json"),
		diagnostics: &lockedBuffer{}, wait: unreachedSaveWait}
	if err := l.begin(); err != nil {
		t.Fatalf("a read-only oversized store failed the session's start: %v", err)
	}
	if info, err := os.Stat(name); err != nil || info.Size() != int64(len(oversized)) {
		t.Fatalf("a read-only store was changed: %v", err)
	}
	failing := &stallingStore{content: bytes.Clone(oversized)}
	err := reclaimStore(failing, true, name, int64(len(oversized)))
	if !errors.Is(err, errStoreUnbounded) || !errors.Is(err, errStalled) {
		t.Fatalf("a failed emptying was not reported as an unbounded store: %v", err)
	}
}
