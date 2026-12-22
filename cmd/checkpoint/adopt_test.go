package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A helper that replaces one which ended saves the restore that the first one
// acknowledged only once the placement names it, and never another one.
func TestANewHelperTakesOverTheRestoreItIsNamed(t *testing.T) {
	privateHelper(t)
	directory, err := harness.NativeDirectory(harness.NativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	pair := []string{helperTarget, filepath.Join(helperTarget, directory), filepath.Join(helperTarget, "workspace")}
	for _, dir := range pair {
		if err = os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// What the agent may have done to the modes of its folders.
	if err = os.Chmod(filepath.Join(helperTarget, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("0", 64)
	if err = requireRestored(); err == nil {
		t.Fatal("a new helper saves before it takes the restore over")
	}
	adopt := func(digest string) error {
		args := []string{checkpoint.AdoptCommand, "--harness", string(harness.NativeCodex), "--sha256", digest,
			"--thread", "01a126e8-288d-7350-9b52-627e16048343"}
		return run(args, nil, io.Discard)
	}
	if err = adopt(digest); err != nil {
		t.Fatal(err)
	}
	if err = requireRestored(); err != nil {
		t.Errorf("after taking it over: %v", err)
	}
	if err = adopt(digest); err != nil {
		t.Errorf("again: %v", err)
	}
	if err = adopt(strings.Repeat("1", 64)); err == nil {
		t.Error("it took over another restore")
	}
	// Nothing in its place, a part missing, or a link or a file instead of a folder:
	// the helper can never save from that volume, which it says with its own code.
	workspaceDir := func() string { return filepath.Join(helperTarget, "workspace") }
	for name, arrange := range map[string]func() error{
		"an empty volume": func() error { return nil },
		"a part missing": func() error {
			return errors.Join(os.Mkdir(helperTarget, 0o700), os.Mkdir(filepath.Join(helperTarget, directory), 0o700))
		},
		"a link": func() error {
			return errors.Join(os.Mkdir(helperTarget, 0o700), os.Mkdir(filepath.Join(helperTarget, directory), 0o700),
				os.Symlink(testutil.PrivateDir(t), workspaceDir()))
		},
		"a file": func() error {
			return errors.Join(os.Mkdir(helperTarget, 0o700), os.Mkdir(filepath.Join(helperTarget, directory), 0o700),
				os.WriteFile(workspaceDir(), nil, 0o600))
		},
	} {
		privateHelper(t)
		if err = arrange(); err != nil {
			t.Fatal(err)
		}
		err = adopt(digest)
		if code := exitCode([]string{checkpoint.AdoptCommand}, err); code != checkpoint.ExitNothingToTakeOver {
			t.Errorf("%s ended with %d: %v", name, code, err)
		}
	}
}
