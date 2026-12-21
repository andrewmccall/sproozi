package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// A helper that replaces one which ended saves the restore that the first one
// acknowledged only once the placement names it, and never another one.
func TestANewHelperTakesOverTheRestoreItIsNamed(t *testing.T) {
	privateHelper(t)
	directory, err := harness.NativeDirectory(harness.NativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{helperTarget, filepath.Join(helperTarget, directory), filepath.Join(helperTarget, "workspace")} {
		if err = os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	digest := strings.Repeat("0", 64)
	if err = requireRestored(); err == nil {
		t.Fatal("a new helper saves before it takes the restore over")
	}
	adopt := func(digest string) error {
		return run([]string{checkpoint.AdoptCommand, "--harness", string(harness.NativeCodex), "--sha256", digest}, nil, io.Discard)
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
	// No restore on the volume: nothing to take over.
	privateHelper(t)
	if err = adopt(digest); err == nil {
		t.Error("it took over a restore that isn't there")
	}
}
