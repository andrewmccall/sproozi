package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// The sessions of a login have as many installation IDs as ran at once, never
// one together, and later sessions use them again.
func TestInstallationIDsAreHeldByOneSessionAndReused(t *testing.T) {
	store := testutil.PrivateDir(t)
	if err := os.Mkdir(filepath.Join(store, "installations"), 0o700); err != nil {
		t.Fatal(err)
	}
	// On Docker the agent can pass through the store, but not open it.
	if err := os.Chmod(store, 0o111); err != nil { //nolint:gosec // the mode the store has.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store, 0o700) }) //nolint:gosec // a private test directory.
	c := config{Harness: harness.NativeCodex, SignInDirectory: store}
	hold := func() (string, *os.File) {
		t.Helper()
		id, held := holdInstallation(c)
		if held == nil || uuid.Validate(id) != nil {
			t.Fatalf("no ID: %q", id)
		}
		t.Cleanup(func() { _ = held.Close() })
		return id, held
	}
	first, one := hold()
	second, two := hold()
	if first == second {
		t.Fatal("two running sessions share an ID")
	}
	_ = one.Close()
	if again, _ := hold(); again != first {
		t.Fatalf("a freed ID was not used again: %s", again)
	}
	_ = two.Close()
	if again, _ := hold(); again != second {
		t.Fatalf("a freed ID was not used again: %s", again)
	}
	for range maxInstallations - 2 {
		hold()
	}
	if id, held := holdInstallation(c); held != nil {
		t.Fatalf("ID %s beyond the bound", id)
	}
}

// Any session of the login can write the store. What it leaves there stops no
// other session and is never taken for an ID.
func TestInstallationIDsSurviveAHostileStore(t *testing.T) {
	store := testutil.PrivateDir(t)
	c := config{Harness: harness.NativeCodex, SignInDirectory: store}
	directory := filepath.Join(store, "installations")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(testutil.PrivateDir(t), "outside")
	write(t, outside, "kept")
	if err := os.Symlink(outside, filepath.Join(directory, uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	for i := range 2 * maxInstallationEntries {
		write(t, filepath.Join(directory, fmt.Sprintf("junk-%d", i)), "x")
	}
	old := uuid.NewString()
	write(t, filepath.Join(directory, old), "contents are ignored")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(directory, old), past, past); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		id, held := holdInstallation(c)
		if held == nil {
			t.Fatal("junk stopped a session from having an ID")
		}
		_ = held.Close()
		if id == old {
			return
		}
	}
	t.Fatal("the junk was not cleared")
}

func TestInstallationIDsFallBackWithoutAWritableStore(t *testing.T) {
	missing := filepath.Join(testutil.PrivateDir(t), "missing")
	file := testutil.PrivateDir(t)
	write(t, filepath.Join(file, "installations"), "a file")
	linked := testutil.PrivateDir(t)
	if err := os.Symlink(testutil.PrivateDir(t), filepath.Join(linked, "installations")); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"", missing, file, linked} {
		if id, held := holdInstallation(config{Harness: harness.NativeCodex, SignInDirectory: directory}); held != nil {
			t.Errorf("%s gave %s", directory, id)
		}
	}
}
