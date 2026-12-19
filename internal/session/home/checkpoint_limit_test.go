package home

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/google/uuid"
)

// largeArtifact is a checkpoint of a session with about mib MiB, in base64.
func largeArtifact(t *testing.T, mib int) ([]byte, string) {
	t.Helper()
	repo, _, _ := testWorkspace(t)
	content := make([]byte, mib<<20/4*3)
	_, _ = rand.Read(content)
	if err := os.WriteFile(filepath.Join(repo, "large.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return testArtifact(t, repo)
}

const homeLimit = 32 << 20

// An administrator's checkpoint limit can be above home's. A session of any size
// there still starts, stops, lists and cancels from home, which keeps the
// checkpoint. Only running it on this machine needs the higher limit.
func TestALimitBelowTheClustersNeverKeepsASessionFromStopping(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mib  int
		runs bool
	}{"small": {1, true}, "40 MiB": {40, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, local, remote, repo := testService(t)
			s.config.Local.MaxCheckpointBytes = homeLimit
			s.stacks[0].config.MaxCheckpointBytes = homeLimit
			s.config.Local.RetainedBytes = 1 << 30
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			if _, err := s.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
				t.Fatal(err)
			}
			data, digest := largeArtifact(t, tc.mib)
			remote.artifact, remote.digest = data, digest
			local.artifact, local.digest = data, digest
			if r := exchange(t, s, Request{Action: ActionStop, ID: id, OperationID: uuid.NewString()}); r.Error != "" ||
				r.Status.Phase != string(PhaseRetained) || r.Status.CheckpointInfo.Bytes != len(data) {
				t.Fatalf("stop: %+v", r)
			}
			if r := exchange(t, s, Request{Action: ActionSessions}); r.Error != "" || len(r.Sessions) != 1 {
				t.Fatalf("list: %+v", r)
			}
			r := exchange(t, s, Request{Action: ActionResume, ID: id, OperationID: uuid.NewString()})
			if tc.runs != (r.Error == "") || !tc.runs && (!r.Rejected || !strings.Contains(r.Error, "local.maxCheckpointBytes")) {
				t.Fatalf("resume here: %+v", r)
			}
			if tc.runs {
				return
			}
			s.config.Local.MaxCheckpointBytes = MaxCheckpointBytes
			s.stacks[0].config.MaxCheckpointBytes = MaxCheckpointBytes
			if r = exchange(t, s, Request{Action: ActionResume, ID: id, OperationID: uuid.NewString()}); r.Error != "" {
				t.Fatalf("resume under the raised limit: %+v", r)
			}
		})
	}
}

// A pull of a session that this machine can't run is refused before it begins,
// or, from an older executor that names no size, before it is claimed. Once the
// limit is raised the same pull brings it here.
func TestPullOfASessionOverTheLimitLeavesItInTheCluster(t *testing.T) {
	t.Parallel()
	for name, sized := range map[string]bool{"an executor that names its size": true, "an older executor": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, source := importedFixture(t)
			source.sized = sized
			s.config.Local.MaxCheckpointBytes = int64(len(source.export.Checkpoint)) - 1
			id, operation := source.export.ID, source.export.OperationID
			_, err := s.Pull(t.Context(), id, operation, testRemote)
			if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "local.maxCheckpointBytes") ||
				!strings.Contains(err.Error(), "in the cluster") {
				t.Fatalf("pull over the limit: %v", err)
			}
			if source.claims != 0 || (source.begins == 0) != sized {
				t.Fatalf("%d begins and %d claims", source.begins, source.claims)
			}
			if _, err = s.readCatalog(id); !os.IsNotExist(err) {
				t.Fatalf("the refused pull was recorded: %v", err)
			}
			s.config.Local.MaxCheckpointBytes = MaxCheckpointBytes
			if _, err = s.Pull(t.Context(), id, operation, testRemote); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A cluster's own sessions, at a home with a lower limit: they start, stop and
// list, and one that fits is pulled. The pull of one that doesn't changes nothing
// in the cluster, because the executor's answer names its size.
func TestAHomeWithALowerLimitUsesAClustersSessions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mib   int
		comes bool
	}{"small": {1, true}, "40 MiB": {40, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, _, _ := testWorkspace(t)
			data, digest := largeArtifact(t, tc.mib)
			c := newClusterOf(t, MaxCheckpointBytes, repo, data, digest)
			m := newMachine(t, c)
			m.config.Local.MaxCheckpointBytes, m.config.Local.RetainedBytes = homeLimit, 1<<30
			listed, err := c.client.List(t.Context(), work.SessionQuery{})
			if err != nil || len(listed) != 1 || listed[0].CheckpointInfo.Bytes != len(data) {
				t.Fatalf("list: %+v %v", listed, err)
			}
			r := m.pull(t, c.id, "")
			if tc.comes {
				if r.Error != "" || !m.holds(c.id) {
					t.Fatalf("pull: %+v", r)
				}
				return
			}
			if !r.Rejected || !strings.Contains(r.Error, "unchanged in the cluster") || m.holds(c.id) {
				t.Fatalf("pull over the limit: %+v", r)
			}
			if _, err = c.owner.Resume(t.Context(), c.id, uuid.NewString(), ""); err != nil {
				t.Fatalf("resume in the cluster after it: %v", err)
			}
		})
	}
}
