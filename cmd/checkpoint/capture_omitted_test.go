package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// secretText is the content of a file outside the workspace that a hostile
// link points at; it must never reach a checkpoint.
const secretText = "outside the workspace root\n"

// captureStoppedData runs capture-stopped as main does and returns its exit
// code and output.
func captureStoppedData(t *testing.T, home, repository string) (int, []byte) {
	t.Helper()
	var out bytes.Buffer
	err := run([]string{captureStopped, "--harness", string(harness.NativeCodex), "--home", home,
		"--workspace", repository, "--thread", resultThread, "--max-bytes", strconv.FormatInt(testLimit, 10)}, nil, &out)
	if err != nil {
		t.Logf("capture-stopped: %v", err)
	}
	return exitCode([]string{captureStopped}, err), out.Bytes()
}

// fixtureClone commits one file in a new repository at dir.
func fixtureClone(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "--template="}, {"add", "."},
		{"-c", "maintenance.auto=false", "commit", "-q", "-m", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// An agent's ordinary actions, a symbolic link or a clone of another
// repository left untracked in the workspace, no longer fail every stop:
// capture-stopped stores everything else, and the checkpoint restores
// without them. A link out of the workspace is still never followed.
func TestCaptureStoppedLeavesOutEntriesItRefuses(t *testing.T) {
	for _, test := range []struct {
		name    string
		setup   func(t *testing.T, repository string)
		omitted string
		reason  string
	}{
		{"untracked symbolic link", func(t *testing.T, repository string) {
			t.Helper()
			if err := os.Symlink("README.md", filepath.Join(repository, "link")); err != nil {
				t.Skip(err)
			}
		}, "link", "a symbolic link"},
		{"untracked clone of another repository", func(t *testing.T, repository string) {
			t.Helper()
			fixtureClone(t, filepath.Join(repository, "vendor-src"))
		}, "vendor-src", "a nested Git repository"},
		{"link out of the workspace", func(t *testing.T, repository string) {
			t.Helper()
			outside := filepath.Join(testutil.PrivateDir(t), "secret")
			if err := os.WriteFile(outside, []byte(secretText), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(repository, "leak")); err != nil {
				t.Skip(err)
			}
		}, "leak", "a symbolic link"},
	} {
		t.Run(test.name, func(t *testing.T) {
			completed := sessionMeta + turnStarted + turnComplete
			home, repository := stoppedCodex(t, resultThread, completed)
			if err := os.WriteFile(filepath.Join(repository, "notes.txt"), []byte("kept\n"), 0600); err != nil {
				t.Fatal(err)
			}
			test.setup(t, repository)
			code, data := captureStoppedData(t, home, repository)
			if code != 0 {
				t.Fatalf("exit code %d, want 0", code)
			}
			archive, _, err := checkpoint.Workspace(data, testLimit)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(archive, []byte(secretText)) {
				t.Fatal("the checkpoint holds the content of a file outside the workspace")
			}
			target := filepath.Join(testutil.PrivateDir(t), "session")
			if _, err = checkpoint.Restore(t.Context(), data, target, testLimit); err != nil {
				t.Fatalf("the checkpoint does not restore: %v", err)
			}
			restored := filepath.Join(target, "workspace")
			for _, kept := range []string{"README.md", "notes.txt"} {
				if _, err = os.Stat(filepath.Join(restored, kept)); err != nil {
					t.Fatalf("%s was not kept: %v", kept, err)
				}
			}
			if _, err = os.Lstat(filepath.Join(restored, test.omitted)); !os.IsNotExist(err) {
				t.Fatalf("%s reached the restored workspace: %v", test.omitted, err)
			}
			omitted, err := checkpoint.Omitted(data, testLimit)
			want := workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: test.omitted, Reason: test.reason}}}
			if err != nil || !reflect.DeepEqual(omitted, want) {
				t.Fatalf("omitted %+v, %v; want %+v", omitted, err, want)
			}
		})
	}
}
