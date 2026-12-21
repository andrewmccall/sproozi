package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

const testLimit = int64(8 << 20)

// privateHelper points the helper's private directory and target at
// temporary directories.
func privateHelper(t *testing.T) {
	t.Helper()
	previousDirectory, previousTarget := helperDirectory, helperTarget
	helperDirectory, helperTarget = testutil.PrivateDir(t), filepath.Join(testutil.PrivateDir(t), "session")
	t.Cleanup(func() { helperDirectory, helperTarget = previousDirectory, previousTarget })
	// hold creates its directory private.
	if err := os.Chmod(helperDirectory, 0700); err != nil {
		t.Fatal(err)
	}
}

// workspaceArtifact captures a one-file Git workspace.
func workspaceArtifact(t *testing.T) []byte {
	t.Helper()
	t.Setenv("HOME", testutil.PrivateDir(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := testutil.PrivateDir(t)
	for _, args := range [][]string{{"init", "-q"}, {"add", "README.md"},
		{"-c", "maintenance.auto=false", "commit", "-q", "-m", "fixture"}} {
		if args[0] == "add" {
			if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("fixture\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	data, err := checkpoint.CaptureLocal(t.Context(), root, nil, testLimit, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func acknowledged(data []byte) checkpoint.Acknowledgement {
	return checkpoint.Acknowledgement{Harness: harness.NativeCodex, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
}

// prepareAs runs the helper's prepare command.
func prepareAs(kind harness.NativeKind, data []byte, output io.Writer) error {
	return run([]string{checkpoint.PrepareCommand, "--harness", string(kind), "--sha256", acknowledged(data).SHA256},
		bytes.NewReader(data), output)
}

func receiptStage(t *testing.T) string {
	t.Helper()
	r, ok, err := readReceipt()
	if err != nil || !ok {
		t.Fatalf("receipt: %v %v", ok, err)
	}
	return r.Stage
}

func assertPrepared(t *testing.T, data []byte, output []byte) {
	t.Helper()
	var meta checkpoint.Acknowledgement
	if err := json.Unmarshal(output, &meta); err != nil || meta != acknowledged(data) {
		t.Fatalf("acknowledgement %s: %v", output, err)
	}
	if stage := receiptStage(t); stage != stageRestored {
		t.Fatalf("receipt stage %q after prepare", stage)
	}
	if _, err := os.Stat(filepath.Join(helperTarget, "workspace", "README.md")); err != nil {
		t.Fatal(err)
	}
	if err := validateRestoredPair(harness.NativeCodex); err != nil {
		t.Fatal(err)
	}
}

// The restoring receipt is in place before the target is published, so a
// crash during publication leaves a receipt naming its stage.
func TestPrepareRecordsRestoringBeforePublishing(t *testing.T) {
	privateHelper(t)
	data := workspaceArtifact(t)
	var during string
	var output bytes.Buffer
	err := restoreOnce(acknowledged(data), &output, func() error {
		during = receiptStage(t)
		return os.MkdirAll(filepath.Join(helperTarget, "workspace"), 0o700)
	})
	if err != nil || during != stageRestoring {
		t.Fatalf("publish saw stage %q: %v", during, err)
	}
	entries, err := os.ReadDir(helperDirectory)
	if err != nil || len(entries) != 1 || entries[0].Name() != helperReceiptName {
		t.Fatalf("helper directory holds %v: %v", entries, err)
	}
}

// A crash after publication but before the acknowledgement used to leave the
// target present with no receipt, which every retry refused. The restoring
// receipt now lets a retry redo the restore.
func TestPrepareRedoesARestoreInterruptedAfterPublishing(t *testing.T) {
	privateHelper(t)
	data := workspaceArtifact(t)
	if err := writeReceipt(restoreReceipt{Stage: stageRestoring, Metadata: acknowledged(data)}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(helperTarget, "workspace"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperTarget, "partial"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := finishAllowed(); err == nil {
		t.Fatal("finish allowed during an unfinished restore")
	}
	var output bytes.Buffer
	if err := prepareAs(harness.NativeCodex, data, &output); err != nil {
		t.Fatal(err)
	}
	assertPrepared(t, data, output.Bytes())
	if _, err := os.Lstat(filepath.Join(helperTarget, "partial")); !os.IsNotExist(err) {
		t.Fatalf("unfinished restore's work kept: %v", err)
	}
	if err := finishAllowed(); err != nil {
		t.Fatal(err)
	}
}

// A crash before publication leaves only the restoring receipt; a retry
// completes the restore.
func TestPrepareCompletesARestoreInterruptedBeforePublishing(t *testing.T) {
	privateHelper(t)
	data := workspaceArtifact(t)
	if err := writeReceipt(restoreReceipt{Stage: stageRestoring, Metadata: acknowledged(data)}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := prepareAs(harness.NativeCodex, data, &output); err != nil {
		t.Fatal(err)
	}
	assertPrepared(t, data, output.Bytes())
	// An identical retry returns the same acknowledgement.
	var again bytes.Buffer
	if err := prepareAs(harness.NativeCodex, data, &again); err != nil ||
		!bytes.Equal(again.Bytes(), output.Bytes()) {
		t.Fatalf("identical retry: %s %v", again.Bytes(), err)
	}
	// Another artifact conflicts, whatever the stage.
	if err := prepareAs(harness.NativeClaude, data, &again); err == nil ||
		!strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("conflicting artifact: %v", err)
	}
}

// A target this helper did not publish is never adopted or removed.
func TestPrepareRefusesATargetWithoutAReceipt(t *testing.T) {
	privateHelper(t)
	data := workspaceArtifact(t)
	if err := os.MkdirAll(helperTarget, 0700); err != nil {
		t.Fatal(err)
	}
	if err := prepareAs(harness.NativeCodex, data, &bytes.Buffer{}); err == nil {
		t.Fatal("existing target adopted")
	}
	if _, ok, err := readReceipt(); ok || err != nil {
		t.Fatalf("receipt written for a refused target: %v %v", ok, err)
	}
}

// damage changes one byte of a saved session.
func damage(data []byte) []byte {
	data = bytes.Clone(data)
	data[len(data)/2] ^= 1
	return data
}

// A restore's failure has a code of its own: 1 is an earlier helper's, which can't
// read what this release saves.
func TestPrepareNamesItsFailure(t *testing.T) {
	privateHelper(t)
	data := workspaceArtifact(t)
	args := []string{checkpoint.PrepareCommand, "--harness", "codex", "--sha256", acknowledged(data).SHA256}
	err := run(args, bytes.NewReader(damage(data)), io.Discard)
	if code := exitCode(args, err); code != checkpoint.ExitPrepareFailed {
		t.Fatalf("exit code %d: %v", code, err)
	}
	if _, err = os.Lstat(helperTarget); !os.IsNotExist(err) {
		t.Fatalf("published a damaged session: %v", err)
	}
	if code := exitCode([]string{"finish"}, errors.New("failed")); code != 1 {
		t.Fatalf("another command's exit code is %d", code)
	}
}

// The helper captures only after its own acknowledged restore. A chat file that can't
// be read to its end is left out of the next capture.
func TestCapture(t *testing.T) {
	privateHelper(t)
	s := interrupted.New(t, harness.NativeCodex)
	args := []string{checkpoint.CaptureCommand, "--harness", string(s.Kind), "--home", s.Home,
		"--workspace", s.Workspace, "--thread", interrupted.Thread}
	code := func(args []string, out io.Writer) int { return exitCode(args, run(args, nil, out)) }
	refused := func(when string) {
		t.Helper()
		if code(args, io.Discard) != checkpoint.ExitCaptureFailed {
			t.Fatalf("captured %s", when)
		}
	}
	refused("without a restore")
	ack := checkpoint.Acknowledgement{Harness: s.Kind, SHA256: strings.Repeat("0", 64)}
	if err := writeReceipt(restoreReceipt{Stage: stageRestoring, Metadata: ack}); err != nil {
		t.Fatal(err)
	}
	refused("during a restore")
	if err := writeReceipt(restoreReceipt{Stage: stageRestored, Metadata: ack}); err != nil {
		t.Fatal(err)
	}
	if got := code(append(args, "--proven"), io.Discard); got != checkpoint.ExitStateRefused {
		t.Fatalf("a task's unended turn: exit code %d", got)
	}
	if err := os.RemoveAll(filepath.Join(s.Workspace, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got := code(args, io.Discard); got != 0 {
		t.Fatalf("a workspace whose Git history is damaged: exit code %d", got)
	}
	head := filepath.Join(s.Workspace, ".git", "HEAD")
	if err := os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	name, err := filepath.Rel(s.Home, s.Journal)
	if err != nil {
		t.Fatal(err)
	}
	(&notes{}).skip(checkpoint.Unread(&checkpoint.ChatChanged{Path: filepath.ToSlash(name)}))
	var out bytes.Buffer
	if got := code(args, &out); got != 0 {
		t.Fatalf("exit code %d", got)
	}
	summary, err := checkpoint.Describe(out.Bytes(), testLimit)
	if err != nil || summary.ThreadID != "" || summary.Unopened == nil || summary.LeftOut == nil {
		t.Fatalf("saved %+v: %v", summary, err)
	}
}
