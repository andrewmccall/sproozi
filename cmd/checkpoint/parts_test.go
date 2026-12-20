package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A try that runs out of time, or is ended, is repeated without the part it was in,
// and everything else is saved.
func TestATryLeavesOutWhatTheLastOneFailedAt(t *testing.T) {
	for part, named := range map[checkpoint.Part]func(checkpoint.Summary) bool{
		checkpoint.PartOpen: func(s checkpoint.Summary) bool {
			return s.Unopened != nil && s.Omitted == nil && s.LeftOut == nil
		},
		checkpoint.PartWorkspace: func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted != nil && s.Omitted.Listed[0].Path == ".git" && s.LeftOut == nil
		},
		checkpoint.PartChats: func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted == nil && s.LeftOut.Count == 1
		},
		checkpoint.PartWriting: func(s checkpoint.Summary) bool {
			return s.ThreadID != "" && s.Omitted != nil && s.LeftOut.Count == 1
		},
	} {
		t.Run(string(part), func(t *testing.T) {
			privateHelper(t)
			t.Cleanup(func() { failed = nil })
			s := interrupted.New(t, harness.NativeCodex)
			rows, err := os.ReadFile(s.Journal)
			if err != nil {
				t.Fatal(err)
			}
			const other = "0badc0de-0000-4000-8000-000000000001"
			rows = bytes.ReplaceAll(rows, []byte(interrupted.Thread), []byte(other))
			if err = os.WriteFile(strings.ReplaceAll(s.Journal, interrupted.Thread, other), rows, 0o600); err != nil {
				t.Fatal(err)
			}
			restored := checkpoint.Acknowledgement{Harness: s.Kind, SHA256: strings.Repeat("0", 64)}
			if err = writeReceipt(restoreReceipt{Stage: stageRestored, Metadata: restored}); err != nil {
				t.Fatal(err)
			}
			args := []string{checkpoint.CaptureCommand, "--harness", string(s.Kind), "--home", s.Home,
				"--workspace", s.Workspace, "--thread", interrupted.Thread}
			// The note that a killed try leaves, and one that a try makes itself when its
			// time is over.
			beginPart(part)
			if part == checkpoint.PartWorkspace {
				if err = privatefs.Replace(helperDirectory, partsName, nil); err != nil {
					t.Fatal(err)
				}
				late := append(args, "--timeout", "1ns")
				if code := exitCode(late, run(late, nil, io.Discard)); code != checkpoint.ExitChatChanged {
					t.Fatalf("a try without time: exit code %d", code)
				}
			}
			if part == checkpoint.PartWorkspace {
				// The second time its files are left out too, and the chats are saved.
				t.Cleanup(func() {
					beginPart(part)
					var out bytes.Buffer
					if err := run(args, nil, &out); err != nil {
						t.Fatal(err)
					}
					summary, err := checkpoint.Describe(out.Bytes(), 64<<20)
					if err != nil || summary.ThreadID == "" || summary.Omitted == nil || summary.Omitted.Listed[0].Path != "." {
						t.Errorf("saved %+v (%+v), %v", summary, summary.Omitted, err)
					}
				})
			}
			for range 2 {
				var out bytes.Buffer
				if err = run(args, nil, &out); err != nil {
					t.Fatal(err)
				}
				r, err := checkpoint.NewReader(bytes.NewReader(out.Bytes()), 64<<20)
				if err != nil {
					t.Fatal(err)
				}
				if err = r.Check(); err != nil || !named(r.Summary) {
					t.Errorf("saved %+v (%+v, %+v, %+v), %v", r.Summary, r.Summary.Unopened, r.Summary.Omitted, r.Summary.LeftOut, err)
				}
				r.Close()
			}
		})
	}
}

// A capture ends one that still runs and that nobody waits for any more, and never
// runs beside it.
func TestACaptureTakesOver(t *testing.T) {
	privateHelper(t)
	held, err := takeOver(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	running := exec.Command("sleep", "600")
	if err = running.Start(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(helperDirectory, lockName)
	if err = os.WriteFile(name, []byte(strconv.Itoa(running.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- errors.Join(running.Wait(), privatefs.UnlockClose(held)) }()
	lock, err := takeOver(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = <-ended; err == nil || err.Error() != "signal: terminated" {
		t.Errorf("the earlier one was not asked to end: %v", err)
	}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = takeOver(over); !errors.Is(err, context.Canceled) {
		t.Errorf("beside one that runs: %v", err)
	}
	if err = privatefs.UnlockClose(lock); err != nil {
		t.Fatal(err)
	}
}

// The check before a stop names what a save would leave out, and touches nothing that a
// later capture goes by.
func TestTheCheckNamesWhatASaveWouldLeaveOut(t *testing.T) {
	privateHelper(t)
	t.Cleanup(func() { failed = nil })
	s := interrupted.New(t, harness.NativeCodex)
	check := func() workspace.Omissions {
		t.Helper()
		var out bytes.Buffer
		var o workspace.Omissions
		args := []string{checkpoint.CheckCommand, "--harness", string(s.Kind), "--home", s.Home, "--workspace", s.Workspace}
		if err := run(args, nil, &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	if o := check(); o.Count != 0 {
		t.Errorf("a whole workspace: %+v", o)
	}
	if err := os.WriteFile(filepath.Join(s.Workspace, ".git", "MERGE_HEAD"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := check(); o.Count != 1 || o.Listed[0].Path != ".git" || len(failed) != 0 {
		t.Errorf("an unfinished merge: %+v, parts %v", o, failed)
	}
}
