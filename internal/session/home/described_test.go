package home

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

// Every command lists all sessions, so the service reads a retained checkpoint
// once, however often it lists it: large ones made it answer too late.
func TestListingReadsEachCheckpointOnce(t *testing.T) {
	t.Parallel()
	s, local, _, _ := testService(t)
	digest := local.digest
	dir, err := s.catalogDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.retainCatalogArtifact(dir, local.artifact, digest); err != nil {
		t.Fatal(err)
	}
	first, _, err := s.checkpointInfo(session.Stopped{CheckpointDigest: digest})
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
