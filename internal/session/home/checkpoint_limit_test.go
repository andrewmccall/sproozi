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
		size int
		runs bool
	}{"under the limit": {underLowLimit, true}, "over the limit": {overLowLimit, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, local, remote, repo := testService(t)
			s.config.Local.MaxCheckpointBytes = lowLimit
			s.stacks[0].config.MaxCheckpointBytes = lowLimit
			s.config.Local.RetainedBytes = 1 << 30
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			if _, err := s.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
				t.Fatal(err)
			}
			data, digest := artifactOf(t, tc.size)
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

// A pull that this machine can't take in is refused before it begins, as a
// session with a pull can't go on in the cluster. An executor before 0.4.0 names
// no size, so there its limit decides. The same pull works once the limit is raised.
func TestPullOfASessionOverTheLimitLeavesItInTheCluster(t *testing.T) {
	t.Parallel()
	for name, sized := range map[string]bool{"an executor that names its size": true, "an older executor": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, source := importedFixture(t)
			source.sized, source.limit = sized, MaxCheckpointBytes
			s.config.Local.MaxCheckpointBytes = int64(len(source.export.Checkpoint)) - 1
			id, operation := source.export.ID, source.export.OperationID
			_, err := s.Pull(t.Context(), id, operation, testRemote)
			if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "local.maxCheckpointBytes") ||
				!strings.Contains(err.Error(), "unchanged in the cluster") {
				t.Fatalf("pull over the limit: %v", err)
			}
			if source.begins != 0 || source.claims != 0 {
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

// A pull whose size can't be asked for begins nothing.
func TestPullBeginsNothingWhenTheExecutorDoesNotAnswer(t *testing.T) {
	t.Parallel()
	down := errors.New("executor unreachable")
	for name, breaks := range map[string]func(*workSourceFixture){
		"about the session": func(f *workSourceFixture) { f.infoErr = down },
		"about its limit":   func(f *workSourceFixture) { f.limitErr = down },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, source := importedFixture(t)
			breaks(source)
			if _, err := s.Pull(t.Context(), source.export.ID, source.export.OperationID, testRemote); !errors.Is(err, down) {
				t.Fatalf("pull: %v", err)
			}
			if source.begins != 0 {
				t.Fatal("the pull began")
			}
		})
	}
}

// Sessions that were running when the catalogue filled up still stop, and can be
// listed. Only what starts next is refused, until there is room.
func TestAFullCatalogueKeepsNoSessionFromStopping(t *testing.T) {
	t.Parallel()
	s, local, remote, repo := testService(t)
	s.config.Local.RetainedBytes = 1 << 30
	ids := []string{uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		startSetup(t, s, id, uuid.NewString(), repo)
		if _, err := s.Move(t.Context(), id, uuid.NewString(), testRemote); err != nil {
			t.Fatal(err)
		}
	}
	// What stops is over the limit this machine takes in, and the two together
	// are over what it retains.
	s.config.Local.MaxCheckpointBytes, s.stacks[0].config.MaxCheckpointBytes = lowLimit, lowLimit
	s.config.Local.RetainedBytes = 1 << 20
	for _, id := range ids {
		data, digest := artifactOf(t, overLowLimit*2)
		remote.artifact, remote.digest = data, digest
		local.artifact, local.digest = data, digest
		if r := exchange(t, s, Request{Action: ActionStop, ID: id, OperationID: uuid.NewString()}); r.Error != "" ||
			r.Status.Phase != string(PhaseRetained) || r.Status.CheckpointInfo.Bytes != len(data) {
			t.Fatalf("stop: %+v", r)
		}
	}
	if r := exchange(t, s, Request{Action: ActionSessions}); r.Error != "" || len(r.Sessions) != len(ids) {
		t.Fatalf("list: %+v", r)
	}
	s.config.Local.MaxCheckpointBytes = MaxCheckpointBytes
	s.stacks[0].config.MaxCheckpointBytes = MaxCheckpointBytes
	resume := Request{Action: ActionResume, ID: ids[1], OperationID: uuid.NewString()}
	if r := exchange(t, s, resume); !r.Rejected || !strings.Contains(r.Error, "local.retainedBytes") {
		t.Fatalf("resume with a full catalogue: %+v", r)
	}
	s.config.Local.RetainedBytes = 1 << 30
	if r := exchange(t, s, resume); r.Error != "" {
		t.Fatalf("resume with room: %+v", r)
	}
}

// A cluster's own sessions, at a home with a lower limit: they start, stop and
// list, and one that fits is pulled. The pull of one that doesn't changes nothing
// in the cluster, because the executor's answer names its size.
func TestAHomeWithALowerLimitUsesAClustersSessions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		size  int
		comes bool
	}{"under the limit": {underLowLimit, true}, "over the limit": {overLowLimit, false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, _, _ := testWorkspace(t)
			data, digest := artifactOf(t, tc.size)
			c := newClusterOf(t, MaxCheckpointBytes, repo, data, digest)
			m := newMachine(t, c)
			m.config.Local.MaxCheckpointBytes, m.config.Local.RetainedBytes = lowLimit, 1<<30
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
