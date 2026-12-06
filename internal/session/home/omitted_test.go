package home

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

// A stop whose capture left workspace entries out reports them, and so does
// every later status of the session, until another stop replaces the
// checkpoint.
func TestStopAndStatusReportWhatTheCheckpointLeftOut(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	stoppedRepo := filepath.Join(testutil.PrivateDir(t), "repository")
	createWorkspace(t, stoppedRepo)
	if err := os.Symlink("unfinished.txt", filepath.Join(stoppedRepo, "link")); err != nil {
		t.Fatal(err)
	}
	local.artifact, local.digest = testArtifact(t, stoppedRepo)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	want := &workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: "link", Reason: "a symbolic link"}}}
	stopped, err := s.Stop(t.Context(), id, uuid.NewString())
	if err != nil || !reflect.DeepEqual(stopped.Omitted, want) {
		t.Fatalf("stop: %+v %v", stopped.Omitted, err)
	}
	status, err := s.Status(id)
	if err != nil || !reflect.DeepEqual(status.Omitted, want) {
		t.Fatalf("status: %+v %v", status.Omitted, err)
	}
}
