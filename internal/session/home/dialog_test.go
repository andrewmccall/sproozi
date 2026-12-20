package home

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A stop or move refused for an open dialog leaves the session and its
// operations as they were, and says what to do. Once the dialog is closed the
// same operation stops the session.
func TestAnOpenDialogLeavesTheSessionAsItWas(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := startedOn(t, s, repo, testLocal)
	before, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	local.dialog = "an open Claude Code dialog to be closed"
	op := uuid.NewString()
	_, stopErr := s.Stop(t.Context(), id, op)
	_, moveErr := s.Move(t.Context(), id, uuid.NewString(), testRemote)
	for _, err := range []error{stopErr, moveErr} {
		told := needsRecovery(err, id, ActionStop)
		if !errors.Is(err, harness.ErrNativeDialogOpen) || !errors.Is(told, ErrRejected) ||
			!strings.Contains(told.Error(), local.dialog) || !strings.Contains(told.Error(), "sproozi attach "+id) ||
			!strings.Contains(told.Error(), "sproozi cancel "+id) {
			t.Fatalf("stop with an open dialog: %v", told)
		}
	}
	after, err := s.readCatalog(id)
	if err != nil || len(after.Operations) != len(before.Operations) || !reflect.DeepEqual(after.Current, before.Current) {
		t.Fatalf("the refused stop changed the session: %+v %v", after, err)
	}
	if st, err := s.Status(id); err != nil || st.Phase != string(session.PhaseActive) {
		t.Fatalf("status after the refused stop: %+v %v", st, err)
	}
	local.dialog = ""
	if st, err := s.Stop(t.Context(), id, op); err != nil || local.stops != 1 {
		t.Fatalf("stop once the dialog is closed: %+v %v", st, err)
	}
}

// A stop refused for what its save would leave out leaves the session and its operations
// as they were, and names both ways on: the same operation stops it either way.
func TestAStopThatWouldLeaveSomethingOutLeavesTheSessionAsItWas(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := startedOn(t, s, repo, testLocal)
	before, err := s.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	local.leavesOut = &workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: "a link", Reason: "a symbolic link"}}}
	op := uuid.NewString()
	_, err = s.StopWhole(t.Context(), id, op)
	told := needsRecovery(err, id, ActionStop)
	if !errors.Is(told, ErrRejected) || !strings.Contains(told.Error(), `"a link": a symbolic link`) ||
		!strings.Contains(told.Error(), "sproozi attach "+id) || !strings.Contains(told.Error(), "sproozi stop "+id+" --anyway") {
		t.Fatalf("stop that would leave something out: %v", told)
	}
	_, err = s.MoveWhole(t.Context(), id, op, testRemote)
	if told = needsRecovery(err, id, ActionRecover); !errors.Is(told, ErrRejected) || !strings.Contains(told.Error(), `"a link": a symbolic link`) ||
		!strings.Contains(told.Error(), "repeat the command with --anyway") {
		t.Fatalf("move that would leave something out: %v", told)
	}
	if after, err := s.readCatalog(id); err != nil || len(after.Operations) != len(before.Operations) {
		t.Fatalf("the refused stop changed the session: %+v %v", after, err)
	}
	if st, err := s.Stop(t.Context(), id, op); err != nil || local.stops != 1 {
		t.Fatalf("stop anyway: %+v %v", st, err)
	}
}
