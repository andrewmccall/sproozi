package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

func TestPrepareLoginCreatesAnEmptyPrivateFileOnce(t *testing.T) {
	dir := filepath.Join(testutil.PrivateDir(t), "login")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".credentials.json")
	if err := prepareLogin(path, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("login file: %v %v", info, err)
	}
	// A later launch keeps the harness's sign-in untouched.
	if err = os.WriteFile(path, []byte(`{"signedIn":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = prepareLogin(path, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != `{"signedIn":true}` {
		t.Fatalf("existing sign-in changed: %s", data)
	}
}

// The helper prepares what a harness keeps beside its login, also in a store
// made before it did, and a bad one never fails the preparation.
func TestInitLoginPreparesTheSignInItems(t *testing.T) {
	claude, err := harness.Managed(harness.NativeClaude)
	if err != nil || len(claude.SignInItems) != 1 {
		t.Fatalf("Claude Code's items: %+v %v", claude.SignInItems, err)
	}
	dir := filepath.Join(testutil.PrivateDir(t), "login")
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, item := filepath.Join(dir, claude.SignInFile), filepath.Join(dir, claude.SignInItems[0].Store)
	if err = os.WriteFile(path, []byte(`{"signedIn":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prepare := func() {
		t.Helper()
		prepareItems(path, os.Getuid(), os.Getgid())
		if info, err := os.Lstat(item); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("the item: %v %v", info, err)
		}
	}
	prepare()
	if err = os.WriteFile(item, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	prepare()
	if data, _ := os.ReadFile(item); string(data) != "kept" {
		t.Fatalf("the item changed: %q", data)
	}
	if err = os.Chmod(item, 0o644); err != nil {
		t.Fatal(err)
	}
	prepare()
	if data, _ := os.ReadFile(path); string(data) != `{"signedIn":true}` {
		t.Fatalf("the sign-in changed: %s", data)
	}
	place := filepath.Join(dir, "place")
	for range 2 {
		if err = prepareItemDirectory(place, os.Getuid(), os.Getgid()); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(place); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory: %v %v", info, err)
	}
}

// Codex's item is a directory for its own supervisor.
func TestInitLoginPreparesCodexsInstallations(t *testing.T) {
	codex, err := harness.Managed(harness.NativeCodex)
	if err != nil || len(codex.SignInItems) != 1 {
		t.Fatalf("Codex's items: %+v %v", codex.SignInItems, err)
	}
	dir := testutil.PrivateDir(t)
	prepareItems(filepath.Join(dir, codex.SignInFile), os.Getuid(), os.Getgid())
	info, err := os.Lstat(filepath.Join(dir, codex.SignInItems[0].Store))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("the installations: %v %v", info, err)
	}
}

func TestPrepareLoginRefusesALinkOrAWiderMode(t *testing.T) {
	dir := filepath.Join(testutil.PrivateDir(t), "login")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".credentials.json")
	if err := os.Symlink("/etc/passwd", path); err != nil {
		t.Fatal(err)
	}
	if err := prepareLogin(path, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("a link was accepted as the login file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareLogin(path, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("a readable login file was accepted")
	}
}

func TestInitLoginOnlyWritesInsideTheLoginMount(t *testing.T) {
	for _, path := range []string{"/workspace/.credentials.json", "/login/nested/.credentials.json", "/login"} {
		if err := initLogin(path, 1000, 1000); err == nil {
			t.Fatalf("init-login accepted %s", path)
		}
	}
}

func TestPrepareLoginKeepsTheDirectoryAndTightensItsMode(t *testing.T) {
	dir := filepath.Join(testutil.PrivateDir(t), "login")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareLogin(filepath.Join(dir, ".credentials.json"), os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o711 {
		t.Fatalf("login directory: %v %v", info, err)
	}
}
