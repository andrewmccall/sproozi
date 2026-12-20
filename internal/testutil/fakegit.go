package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// FakeGit puts a git first on PATH that runs shell first, with $all as its arguments
// joined by spaces, and then the real Git. It changes the environment, so the test can't
// run in parallel.
func FakeGit(t testing.TB, shell string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip(err)
	}
	dir := PrivateDir(t)
	script := "#!/bin/sh\nall=\" $* \"\n" + shell + "\nexec '" + strings.ReplaceAll(real, "'", "") + "' \"$@\"\n"
	if err = os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
