package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// restoredHelper is a helper that has restored s's saved session, and the arguments
// of a capture of it.
func restoredHelper(t *testing.T, s *interrupted.Sandbox) []string {
	t.Helper()
	privateHelper(t)
	ack := checkpoint.Acknowledgement{Harness: s.Kind, SHA256: strings.Repeat("0", 64)}
	if err := writeReceipt(restoreReceipt{Stage: stageRestored, Metadata: ack}); err != nil {
		t.Fatal(err)
	}
	return []string{checkpoint.CaptureCommand, "--harness", string(s.Kind), "--home", s.Home,
		"--workspace", s.Workspace, "--thread", interrupted.Thread}
}

// A capture that another one asked to end, as when a stop is repeated after the service
// restarted, says nothing about any part: the next one saves everything.
func TestACaptureThatWasAskedToEndCostsNothing(t *testing.T) {
	s := interrupted.New(t, harness.NativeCodex)
	args := restoredHelper(t, s)
	c, err := parseCommand(args[0], args[1:])
	if err != nil {
		t.Fatal(err)
	}
	// It is asked to end before it reads anything that takes time.
	ended, end := context.WithCancel(t.Context())
	end()
	if err = c.capture(ended, io.Discard); err == nil {
		t.Fatal("it saved after it was asked to end")
	}
	var out bytes.Buffer
	if err = run(args, nil, &out); err != nil {
		t.Fatal(err)
	}
	saved, err := checkpoint.Describe(out.Bytes(), 64<<20)
	if err != nil || saved.Omitted != nil || saved.LeftOut != nil {
		t.Errorf("after one that was asked to end: %+v, %+v, %v", saved.Omitted, saved.LeftOut, err)
	}
}

// Git that is killed by itself, as for want of memory, is tried again, and then the
// history is left out: the stop never fails for good.
func TestGitThatIsKilledCostsOnlyTheHistory(t *testing.T) {
	s := interrupted.New(t, harness.NativeCodex)
	args := restoredHelper(t, s)
	testutil.FakeGit(t, `case "$PWD $all" in */empty*) ;; *" pack-objects "*) kill -9 $$;; esac`)
	codes := []int{}
	for range 4 {
		var out bytes.Buffer
		code := exitCode(args, run(args, nil, &out))
		if codes = append(codes, code); code != 0 {
			continue
		}
		saved, err := checkpoint.Describe(out.Bytes(), 64<<20)
		if err != nil || saved.Omitted == nil || saved.Omitted.Listed[0].Path != ".git" || saved.ThreadID == "" {
			t.Errorf("saved %+v, %v", saved.Omitted, err)
		}
		return
	}
	t.Errorf("never saved: exit codes %v", codes)
}

var _ = os.Getpid
