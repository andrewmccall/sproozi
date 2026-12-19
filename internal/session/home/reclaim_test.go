package home

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/session"
)

// prunedPlacement is a placement that bounds and prunes what it keeps.
type prunedPlacement struct {
	*placementFixture
	refuse error
	closed map[string]bool
}

func (p *prunedPlacement) RoomFor(int64) error { return p.refuse }
func (p *prunedPlacement) Prune(closed func(session.Launch) (bool, error)) error {
	p.closed = map[string]bool{}
	var errs []error
	for _, o := range p.rows {
		ok, err := closed(o.Launch)
		p.closed[o.Launch.ExecutionID] = ok
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Stopping and resuming never fills this machine: each stop's checkpoint takes the
// place of the one before, so a session can go on for ever in the room of two.
func TestStoppingAndResumingNeverFillsThisMachine(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	s.config.Local.RetainedBytes = s.config.Local.MaxCheckpointBytes + 5<<20
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	for round := range 8 {
		local.artifact, local.digest = largeArtifact(t, 2)
		if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
			t.Fatalf("stop %d: %v", round, err)
		}
		if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
			t.Fatalf("resume %d: %v", round, err)
		}
	}
	last := local.digest
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	s.reclaim()
	for _, kept := range []string{"sessions/*.checkpoint", "journal/checkpoints/*", "journal/workspaces/*"} {
		names, err := filepath.Glob(filepath.Join(s.config.Directory, kept))
		want := 1
		if strings.Contains(kept, "workspaces") {
			want = 0
		}
		if err != nil || len(names) != want || want == 1 && !strings.Contains(names[0], last) {
			t.Fatalf("%s holds %v, want %d: %v", kept, names, want, err)
		}
	}
	if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatalf("resume from what is left: %v", err)
	}
}

// A visit is closed once its session went on without it or was removed, and not
// while it runs, or when its journal was lost.
func TestAVisitOfALostJournalIsNotClosed(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	p := &prunedPlacement{placementFixture: local}
	s.placements[s.config.Local.Name] = p
	id, gone := uuid.NewString(), uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	startSetup(t, s, gone, uuid.NewString(), repo)
	s.reclaim()
	if p.closed[id] || p.closed[gone] {
		t.Fatalf("closed while running: %v", p.closed)
	}
	for _, stop := range []string{id, gone} {
		if _, err := s.Stop(t.Context(), stop, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Remove(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	if !p.closed[id] || !p.closed[gone] {
		t.Fatalf("after a stop and an rm: %v", p.closed)
	}
	if err := os.Remove(filepath.Join(s.config.Directory, "journal", id+".json")); err != nil {
		t.Fatal(err)
	}
	s.reclaim()
	if p.closed[id] || !p.closed[gone] {
		t.Fatalf("with a lost journal: %v", p.closed)
	}
}

// A resume or run that the placement has no room for changes nothing: no
// execution is made for it, however often it is tried.
func TestAFullPlacementRefusesBeforeAnExecutionExists(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	p := &prunedPlacement{placementFixture: local}
	s.placements[s.config.Local.Name] = p
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	before, err := s.coordinator.List()
	if err != nil {
		t.Fatal(err)
	}
	p.refuse = &session.StartRefused{Reason: "local.retainedBytes is full"}
	for range 3 {
		_, resumeErr := s.Resume(t.Context(), id, uuid.NewString(), nil)
		_, startErr := s.Start(t.Context(), uuid.NewString(), uuid.NewString(), repo, "", nil, nil)
		if !errors.Is(resumeErr, ErrRejected) || !errors.Is(startErr, ErrRejected) ||
			!strings.Contains(resumeErr.Error(), "local.retainedBytes") {
			t.Fatalf("resume: %v; run: %v", resumeErr, startErr)
		}
	}
	if after, err := s.coordinator.List(); err != nil || len(after) != len(before) {
		t.Fatalf("executions went from %d to %d: %v", len(before), len(after), err)
	}
	p.refuse = nil
	if _, err = s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
}

// Nothing is deleted while the checkpoint that a session needs is missing: an
// earlier one may be the best that is left.
func TestReclaimKeepsEverythingWhenANeededCheckpointIsMissing(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	first := local.digest
	if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	local.artifact, local.digest = largeArtifact(t, 1)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.config.Directory, "sessions")
	if err := os.Remove(filepath.Join(dir, local.digest+".checkpoint")); err != nil {
		t.Fatal(err)
	}
	s.reclaim()
	for _, name := range []string{filepath.Join(dir, first+".checkpoint"),
		filepath.Join(s.config.Directory, "journal", "checkpoints", first+".json")} {
		if _, err := os.Stat(name); err != nil {
			t.Fatal(err)
		}
	}
}
