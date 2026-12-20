package home

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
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

// keptContent lists what the machine keeps of sessions' work.
func keptContent(t *testing.T, s *Service) []string {
	t.Helper()
	var kept []string
	for _, pattern := range []string{"sessions/*.checkpoint", "journal/checkpoints/*", "journal/workspaces/*"} {
		names, err := filepath.Glob(filepath.Join(s.config.Directory, pattern))
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, names...)
	}
	return kept
}

// Nothing is deleted, not even by rm, while one file that says what is needed, or
// holds it, can't be used; the listing and every refusal for lack of room name that
// file. Once it can be used again, clean-up goes on.
func TestOneUnusableFileHoldsAllDeletion(t *testing.T) {
	t.Parallel()
	empty := func(data []byte) []byte { return data[:0] }
	for name, test := range map[string]struct {
		// path names the file of the session that damage changes; nil removes it.
		path     func(t *testing.T, s *Service, id, pulled string) string
		damage   func([]byte) []byte
		turnless bool
		// running leaves the session's last stop out of the catalogue.
		running bool
	}{
		"empty entry of a pulled session": {damage: empty, path: func(_ *testing.T, _ *Service, _, pulled string) string {
			return "sessions/" + pulled + ".json"
		}},
		"entry that is no JSON": {damage: func(d []byte) []byte { return d[:len(d)/2] },
			path: func(_ *testing.T, _ *Service, id, _ string) string { return "sessions/" + id + ".json" }},
		"empty journal without a conversation": {damage: empty, turnless: true,
			path: func(_ *testing.T, _ *Service, id, _ string) string { return "journal/" + id + ".json" }},
		"missing journal without a conversation": {turnless: true,
			path: func(_ *testing.T, _ *Service, id, _ string) string { return "journal/" + id + ".json" }},
		"empty journal of a stop not retired": {damage: empty, running: true,
			path: func(_ *testing.T, _ *Service, id, _ string) string { return "journal/" + id + ".json" }},
		"truncated last checkpoint": {damage: func(d []byte) []byte { return d[:len(d)/2] },
			path: func(t *testing.T, s *Service, id, _ string) string {
				r, err := s.readCatalog(id)
				if err != nil {
					t.Fatal(err)
				}
				return "sessions/" + r.Committed.CheckpointDigest + ".checkpoint"
			}},
		"truncated last checkpoint of an execution": {damage: func(d []byte) []byte { return d[:len(d)/2] },
			path: func(t *testing.T, s *Service, id, _ string) string {
				r, err := s.coordinator.Inspect(id)
				if err != nil {
					t.Fatal(err)
				}
				return "journal/" + r.Checkpoint.Path
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, local, source := importedFixture(t)
			pulled := source.export.ID
			if _, err := s.Pull(t.Context(), pulled, source.export.OperationID, testRemote); err != nil {
				t.Fatal(err)
			}
			repo, _, _ := testWorkspace(t)
			id, other := uuid.NewString(), uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			startSetup(t, s, other, uuid.NewString(), repo)
			local.artifact, local.digest = largeArtifact(t, 1)
			local.turnless = test.turnless
			if test.running {
				if _, err := s.coordinator.Finalize(t.Context(), id, uuid.NewString()); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			local.turnless = false
			local.artifact, local.digest = largeArtifact(t, 1)
			if _, err := s.Stop(t.Context(), other, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.config.Directory, test.path(t, s, id, pulled))
			good, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if test.damage == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, test.damage(good), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := keptContent(t, s)
			s.reclaim()
			if _, err = s.Remove(t.Context(), other); err != nil {
				t.Fatalf("rm of another session: %v", err)
			}
			if after := keptContent(t, s); !slices.Equal(after, before) {
				t.Fatalf("deleted beside an unusable file:\n%v\nleft\n%v", before, after)
			}
			if r := exchange(t, s, Request{Action: ActionSessions}); !strings.Contains(r.CleanupHeld, path) {
				t.Fatalf("the listing says clean-up is held by %q, want %s", r.CleanupHeld, path)
			}
			s.config.Local.RetainedBytes = 1
			if _, err = s.Start(t.Context(), uuid.NewString(), uuid.NewString(), repo, "", nil, nil); !errors.Is(err, ErrRejected) ||
				!strings.Contains(err.Error(), path) {
				t.Fatalf("a refusal for lack of room doesn't name %s: %v", path, err)
			}
			if err = os.WriteFile(path, good, 0o600); err != nil {
				t.Fatal(err)
			}
			s.reclaim()
			if after := keptContent(t, s); len(after) >= len(before) || s.held() != "" {
				t.Fatalf("with the file back, clean-up left %v, held by %q", after, s.held())
			}
		})
	}
}

// A service killed anywhere in its clean-up has deleted some of the files that the
// clean-up deletes. Whichever they are, the next finishes it, and the session goes on.
func TestAKilledCleanUpIsFinishedByTheNext(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	for range 2 {
		local.artifact, local.digest = largeArtifact(t, 1)
		if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
			t.Fatal(err)
		}
	}
	local.artifact, local.digest = largeArtifact(t, 1)
	if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	contents := map[string][]byte{}
	for _, path := range keptContent(t, s) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		contents[path] = data
	}
	s.reclaim()
	want := keptContent(t, s)
	var deleted []string
	for path := range contents {
		if !slices.Contains(want, path) {
			deleted = append(deleted, path)
		}
	}
	if len(deleted) < 2 || len(deleted) > 8 {
		t.Fatalf("the clean-up deleted %v", deleted)
	}
	for killed := range 1 << len(deleted) {
		for i, path := range deleted {
			if killed>>i&1 == 0 {
				if err := os.WriteFile(path, contents[path], 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		// A new process has checked nothing yet.
		s.intact = nil
		s.reclaim()
		if got := keptContent(t, s); !slices.Equal(got, want) || s.held() != "" {
			t.Fatalf("after a kill %b the next left %v, want %v, held by %q", killed, got, want, s.held())
		}
	}
	if _, err := s.Resume(t.Context(), id, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
}

// A clean-up beside a pull never takes the checkpoint the pull has just stored.
func TestAPullBesideCleanUpKeepsItsCheckpoint(t *testing.T) {
	t.Parallel()
	s, _, source := importedFixture(t)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
				s.reclaim()
			}
		}
	}()
	for range 20 {
		source.export.ID, source.export.OperationID = uuid.NewString(), uuid.NewString()
		id := source.export.ID
		if _, err := s.Pull(t.Context(), id, source.export.OperationID, testRemote); err != nil {
			t.Fatal(err)
		}
		if _, err := s.catalogArtifact(source.export.Stopped.CheckpointDigest); err != nil {
			t.Fatalf("the pulled checkpoint: %v", err)
		}
		if _, err := s.Remove(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	<-stopped
	if reason := s.held(); reason != "" {
		t.Fatalf("held by %s", reason)
	}
}

// However each visit ended, the clean-up leaves what the next one starts from and
// nothing else: the conversation a quit agent saved, files only, or, when a visit
// kept nothing, what it had started from itself.
func TestCleanUpKeepsWhatEachEndingLeft(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	files, conversation := "", ""
	for i, ending := range []string{"nothing", "files", "nothing", "files", "quit", "nothing", "quit", "nothing"} {
		if ending == "quit" {
			local.artifact, local.digest = largeArtifact(t, 1)
			conversation = local.digest
		}
		local.ended = func(stopped *session.Stopped) {
			stopped.Exit = &session.Exit{Cause: harness.NativeExitSelf}
			if ending == "quit" {
				return
			}
			stopped.ThreadID, stopped.Checkpoint, stopped.CheckpointDigest = stopped.Launch.ThreadID, nil, ""
			stopped.Exit.Lost = session.LostAll
			if ending == "files" {
				stopped.Exit.Lost, stopped.Workspace = "", fmt.Appendf(nil, "files %d", i)
				files = fmt.Sprintf("%x", sha256.Sum256(stopped.Workspace))
			}
		}
		if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
			t.Fatalf("%d, %s: %v", i, ending, err)
		}
		s.reclaim()
		// The first visit's files are what start captured of the repository.
		want, kept := 1, keptContent(t, s)
		if conversation != "" {
			want = 2
		}
		if len(kept) != want || s.held() != "" {
			t.Fatalf("%d, %s: kept %v, want %d, held by %q", i, ending, kept, want, s.held())
		}
		status, err := s.Resume(t.Context(), id, uuid.NewString(), nil)
		if err != nil {
			t.Fatalf("%d, %s: resume: %v", i, ending, err)
		}
		active := status.Session.Active.Launch
		if active.CheckpointDigest != conversation ||
			conversation == "" && files != "" && status.Session.Workspace != files {
			t.Fatalf("%d, %s: the next visit starts from checkpoint %q, files %q; want %q, %q", i, ending,
				active.CheckpointDigest, status.Session.Workspace, conversation, files)
		}
	}
}
