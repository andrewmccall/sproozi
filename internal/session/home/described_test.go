package home

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

// Every command lists all sessions, so the service reads a retained checkpoint
// once, however often it lists it: large ones made it answer too late.
func TestListingReadsEachCheckpointOnce(t *testing.T) {
	t.Parallel()
	s, local, _, _ := testService(t)
	digest := local.digest
	if err := s.retainCatalogArtifact(local.artifact, digest); err != nil {
		t.Fatal(err)
	}
	first, _, err := s.checkpointInfo(session.Stopped{CheckpointDigest: digest})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := s.catalogDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(dir, digest+".checkpoint")); err != nil {
		t.Fatal(err)
	}
	again, _, err := s.checkpointInfo(session.Stopped{CheckpointDigest: digest})
	if err != nil || again.SHA256 != first.SHA256 || again.Bytes != first.Bytes {
		t.Fatalf("read again: %+v %v", again, err)
	}
}

// A limit lowered below a saved session names the setting: no listing works.
func TestListingNamesALimitBelowASavedCheckpoint(t *testing.T) {
	t.Parallel()
	s, local, _, _ := testService(t)
	if err := s.retainCatalogArtifact(local.artifact, local.digest); err != nil {
		t.Fatal(err)
	}
	s.config.Local.MaxCheckpointBytes = int64(len(local.artifact)) - 1
	if _, _, err := s.checkpointInfo(session.Stopped{CheckpointDigest: local.digest}); err == nil ||
		!strings.Contains(err.Error(), "local.maxCheckpointBytes") {
		t.Fatalf("a checkpoint over the limit: %v", err)
	}
}
