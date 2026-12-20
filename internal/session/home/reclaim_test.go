package home

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// prunedPlacement is a placement that bounds and prunes what it keeps.
type prunedPlacement struct {
	*placementFixture
	refuse error
	closed map[string]bool
	// ended lists the executions that EndVisits was asked to end.
	ended []string
}

func (p *prunedPlacement) EndVisits(_ context.Context, execution string) error {
	p.ended = append(p.ended, execution)
	return nil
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
	local.turnless = true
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
	last := []string{filepath.Join(dir, local.digest+".checkpoint"),
		filepath.Join(s.config.Directory, "journal", "checkpoints", local.digest+".json")}
	for _, name := range last {
		remove(t, name)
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

// damagedMachine is a machine with a pulled session, one stopped session and a running one
// whose file a test damages, and another stopped and another running session.
type damagedMachine struct {
	*Service
	local             *prunedPlacement
	source            *workSourceFixture
	id, pulled, other string
	running           string
}

// newDamagedMachine leaves the machine's session id "stopped", "files" for one stopped with
// no conversation, "running", or "unretired" for a stop its entry doesn't have yet.
func newDamagedMachine(t *testing.T, state string) damagedMachine {
	t.Helper()
	s, local, source := importedFixture(t)
	p := &prunedPlacement{placementFixture: local}
	s.placements[s.config.Local.Name] = p
	m := damagedMachine{Service: s, local: p, source: source, id: uuid.NewString(), pulled: source.export.ID,
		other: uuid.NewString(), running: uuid.NewString()}
	if _, err := s.Pull(t.Context(), m.pulled, source.export.OperationID, testRemote); err != nil {
		t.Fatal(err)
	}
	repo, _, _ := testWorkspace(t)
	for _, id := range []string{m.id, m.other, m.running} {
		startSetup(t, s, id, uuid.NewString(), repo)
	}
	stop := func(id string) {
		t.Helper()
		local.artifact, local.digest = largeArtifact(t, 1)
		if _, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	switch state {
	case "files":
		local.turnless = true
		stop(m.id)
		local.turnless = false
	case "stopped":
		stop(m.id)
	case "unretired":
		local.artifact, local.digest = largeArtifact(t, 1)
		if _, err := s.coordinator.Finalize(t.Context(), m.id, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	stop(m.other)
	return m
}

// file is the path of one of the machine's files.
func (m damagedMachine) file(parts ...string) string {
	return filepath.Join(append([]string{m.config.Directory}, parts...)...)
}

func (m damagedMachine) last(t *testing.T, id string) string {
	t.Helper()
	r, err := m.readCatalog(id)
	if err != nil {
		t.Fatal(err)
	}
	return r.Committed.CheckpointDigest
}

func halve(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err == nil {
		err = os.Truncate(path, info.Size()/2)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// One damaged session keeps no other from being listed, resumed or stopped. The
// listing says what is wrong with it and which command gets out of it. Until that
// command nothing is deleted, and after it clean-up goes on.
func TestTheWayOutOfADamagedSession(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		state string
		// damage changes a file of one session and returns that session and the
		// file's name.
		damage func(t *testing.T, m damagedMachine) (id, file string)
		// ended says that what may still run is stopped without its journal.
		ended bool
		// stopped says that the entry tells that nothing runs anywhere.
		stopped bool
	}{
		"empty entry of a pulled session": {state: "stopped", ended: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("sessions", m.pulled+".json"))
			return m.pulled, m.pulled + ".json"
		}},
		"entry cut short": {state: "stopped", damage: func(t *testing.T, m damagedMachine) (string, string) {
			halve(t, m.file("sessions", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"empty entry of a running session": {state: "running", damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("sessions", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"empty entry and journal": {state: "files", ended: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("sessions", m.id+".json"))
			empty(t, m.file("journal", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"empty journal without a conversation": {state: "files", ended: true, stopped: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("journal", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"missing journal without a conversation": {state: "files", ended: true, stopped: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			remove(t, m.file("journal", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"empty journal of a running session": {state: "running", ended: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("journal", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"empty journal of a stop not retired": {state: "unretired", ended: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			empty(t, m.file("journal", m.id+".json"))
			return m.id, m.id + ".json"
		}},
		"journal no session has": {state: "stopped", ended: true, damage: func(t *testing.T, m damagedMachine) (string, string) {
			id := uuid.NewString()
			if err := testutil.WriteFile(m.file("journal", id+".json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			return id, id + ".json"
		}},
		"workspace cut short": {state: "files", damage: func(t *testing.T, m damagedMachine) (string, string) {
			r, err := m.coordinator.Inspect(m.id)
			if err != nil {
				t.Fatal(err)
			}
			names, err := filepath.Glob(m.file("journal", "workspaces", r.Workspace+"*"))
			if err != nil || len(names) != 1 {
				t.Fatalf("workspace: %v %v", names, err)
			}
			halve(t, names[0])
			return m.id, filepath.Base(names[0])
		}},
		"only copy of a checkpoint cut short": {state: "stopped", damage: func(t *testing.T, m damagedMachine) (string, string) {
			m.onlyCopy(t, m.pulled)
			halve(t, m.file("sessions", m.last(t, m.pulled)+".checkpoint"))
			return m.pulled, m.last(t, m.pulled) + ".checkpoint"
		}},
		"only copy of a checkpoint missing": {state: "stopped", damage: func(t *testing.T, m damagedMachine) (string, string) {
			m.onlyCopy(t, m.pulled)
			remove(t, m.file("sessions", m.last(t, m.pulled)+".checkpoint"))
			return m.pulled, m.last(t, m.pulled) + ".checkpoint"
		}},
		"both copies of a checkpoint cut short": {state: "stopped", damage: func(t *testing.T, m damagedMachine) (string, string) {
			halve(t, m.file("sessions", m.last(t, m.id)+".checkpoint"))
			halve(t, m.file("journal", "checkpoints", m.last(t, m.id)+".json"))
			return m.id, m.last(t, m.id) + ".checkpoint"
		}},
		"checkpoint of an unfinished pull": {state: "stopped", damage: func(t *testing.T, m damagedMachine) (string, string) {
			r, err := m.readCatalog(m.pulled)
			if err != nil {
				t.Fatal(err)
			}
			r.Claimed = false
			if err = m.saveCatalog(r); err != nil {
				t.Fatal(err)
			}
			m.onlyCopy(t, m.pulled)
			halve(t, m.file("sessions", m.last(t, m.pulled)+".checkpoint"))
			return m.pulled, m.last(t, m.pulled) + ".checkpoint"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newDamagedMachine(t, test.state)
			id, file := test.damage(t, m)
			before := keptContent(t, m.Service)
			m.reclaim()
			if after := keptContent(t, m.Service); !slices.Equal(after, before) {
				t.Fatalf("deleted beside a damaged session:\n%v\nleft\n%v", before, after)
			}

			next := m.listed(t, id, file)
			r := exchange(t, m.Service, Request{Action: ActionResume, ID: id, OperationID: uuid.NewString()})
			if !r.Rejected || !strings.Contains(r.Error, next) {
				t.Fatalf("resume of the damaged session doesn't say what to do: %+v", r)
			}
			if _, err := m.Resume(t.Context(), m.other, uuid.NewString(), nil); err != nil {
				t.Fatalf("resume of another session: %v", err)
			}
			if _, err := m.Stop(t.Context(), m.running, uuid.NewString()); err != nil {
				t.Fatalf("stop of another session: %v", err)
			}

			// What the listing says to do.
			command, ok := strings.CutPrefix(next, "sproozi rm ")
			if !ok || command != id {
				t.Fatalf("the next command is %q", next)
			}
			if r = exchange(t, m.Service, Request{Action: ActionRemove, ID: command}); r.Error != "" || r.Status.Problem == "" {
				t.Fatalf("%s: %+v", next, r)
			}
			if unknown := test.ended && !test.stopped; r.Status.ClusterUnknown != unknown {
				t.Fatalf("rm says %v of whether it can't tell about a cluster, want %v", r.Status.ClusterUnknown, unknown)
			}
			if test.ended != slices.Contains(m.local.ended, id) {
				t.Fatalf("ended by the placement alone: %v, want %v", m.local.ended, test.ended)
			}
			for _, o := range m.local.rows {
				if !test.ended && o.Launch.ExecutionID == id && o.State != session.PlacementStopped {
					t.Fatalf("a visit of the removed session still runs: %+v", o)
				}
			}
			r = exchange(t, m.Service, Request{Action: ActionSessions})
			if r.Error != "" || r.CleanupHeld != "" ||
				slices.ContainsFunc(r.Sessions, func(s Status) bool { return s.ID == id || s.Problem != "" }) {
				t.Fatalf("after %s: %+v", next, r)
			}
			m.collected(t, r.Sessions)
		})
	}
}

// listed checks that only session id is damaged by file, and returns the command that
// its listing, its status and the held clean-up name.
func (m damagedMachine) listed(t *testing.T, id, file string) string {
	t.Helper()
	r := exchange(t, m.Service, Request{Action: ActionSessions})
	next := ""
	for _, s := range r.Sessions {
		if s.Problem == "" != (s.ID != id) ||
			(s.Phase == string(PhaseDamaged) || s.Phase == string(PhaseNeedsUpdate)) != (s.ID == id) {
			t.Fatalf("listed %+v; only %s is damaged", s, id)
		}
		if s.ID == id {
			next = s.Next
			if !strings.Contains(s.Problem, file) {
				t.Fatalf("the problem %q doesn't name %s", s.Problem, file)
			}
		}
	}
	for _, want := range []string{id, m.id, m.pulled, m.other, m.running} {
		if n := slices.IndexFunc(r.Sessions, func(s Status) bool { return s.ID == want }); r.Error != "" || n < 0 {
			t.Fatalf("the listing lacks %s: %+v", want, r)
		}
	}
	if !strings.Contains(r.CleanupHeld, file) || !strings.Contains(r.CleanupHeld, next) {
		t.Fatalf("clean-up is held by %q, want %s and %q", r.CleanupHeld, file, next)
	}
	if r = exchange(t, m.Service, Request{Action: ActionStatus, ID: id}); r.Error != "" || r.Status.Next != next {
		t.Fatalf("status: %+v", r)
	}
	return next
}

// collected checks that the catalogue keeps only the checkpoints of sessions.
func (m damagedMachine) collected(t *testing.T, sessions []Status) {
	t.Helper()
	wanted := map[string]bool{}
	for _, s := range sessions {
		if s.CheckpointInfo != nil {
			wanted[s.CheckpointInfo.SHA256] = true
		}
	}
	catalogue, err := filepath.Glob(m.file("sessions", "*.checkpoint"))
	if err != nil || len(catalogue) > len(wanted) {
		t.Fatalf("clean-up didn't go on: %v for %v, %v", catalogue, wanted, err)
	}
}

// onlyCopy deletes the copies that executions keep of a session's last checkpoint.
func (m damagedMachine) onlyCopy(t *testing.T, id string) {
	t.Helper()
	err := os.Remove(m.file("journal", "checkpoints", m.last(t, id)+".json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func empty(t *testing.T, path string) {
	t.Helper()
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// Damage to what a session doesn't need, or has twice, takes nothing from anyone:
// the session goes on and clean-up does too.
func TestDamageThatLosesNothingIsNoDamage(t *testing.T) {
	t.Parallel()
	for name, damage := range map[string]func(t *testing.T, m damagedMachine){
		"journal of an execution with its checkpoint kept": func(t *testing.T, m damagedMachine) {
			empty(t, m.file("journal", m.id+".json"))
		},
		"that journal missing": func(t *testing.T, m damagedMachine) { remove(t, m.file("journal", m.id+".json")) },
		"checkpoint cut short, with a copy": func(t *testing.T, m damagedMachine) {
			halve(t, m.file("sessions", m.last(t, m.id)+".checkpoint"))
		},
		"checkpoint missing, with a copy": func(t *testing.T, m damagedMachine) {
			remove(t, m.file("sessions", m.last(t, m.id)+".checkpoint"))
		},
		"the copy cut short": func(t *testing.T, m damagedMachine) {
			halve(t, m.file("journal", "checkpoints", m.last(t, m.id)+".json"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newDamagedMachine(t, "stopped")
			digest := m.last(t, m.id)
			damage(t, m)
			r := exchange(t, m.Service, Request{Action: ActionSessions})
			if r.Error != "" || slices.ContainsFunc(r.Sessions, func(s Status) bool { return s.Problem != "" }) {
				t.Fatalf("listed %+v", r)
			}
			m.reclaim()
			if reason := m.held(); reason != "" {
				t.Fatalf("held by %s", reason)
			}
			if _, err := readArtifact(m.file("sessions"), digest); err != nil {
				t.Fatal(err)
			}
			data, err := m.catalogArtifact(digest)
			if err != nil {
				t.Fatal(err)
			}
			m.local.artifact, m.local.digest = data, digest
			for range 2 {
				if _, err := m.Resume(t.Context(), m.id, uuid.NewString(), nil); err != nil {
					t.Fatal(err)
				}
				if _, err := m.Stop(t.Context(), m.id, uuid.NewString()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.Remove(t.Context(), m.id); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A file that a newer release wrote is whole. Everything says to update, rm included,
// nothing is deleted, and the release that can read the file goes on with the session.
func TestAFileOfANewerReleaseIsKeptForIt(t *testing.T) {
	t.Parallel()
	set := func(field string, value any) func(map[string]any) { return func(f map[string]any) { f[field] = value } }
	for name, test := range map[string]struct {
		state, dir string
		write      func(map[string]any)
	}{
		"entry with a new field":                      {"stopped", "sessions", set("future", true)},
		"entry of a later version":                    {"stopped", "sessions", set("version", catalogVersion+1)},
		"entry with a new value":                      {"stopped", "sessions", set("source", "")},
		"journal of a running session":                {"running", "journal", set("future", true)},
		"journal of a later version":                  {"running", "journal", set("version", session.JournalVersion+1)},
		"journal of a new agent":                      {"running", "journal", set("harness", "future-agent")},
		"journal of a session without a conversation": {"files", "journal", set("future", true)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newDamagedMachine(t, test.state)
			path := m.file(test.dir, m.id+".json")
			ours, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err = json.Unmarshal(ours, &fields); err != nil {
				t.Fatal(err)
			}
			test.write(fields)
			newer, err := json.Marshal(fields)
			if err == nil {
				err = testutil.WriteFile(path, newer, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			kept := keptContent(t, m.Service)
			m.reclaim()
			if next := m.listed(t, m.id, m.id+".json"); next != updateFirst {
				t.Fatalf("the way out is %q", next)
			}
			texts := []string{m.held()}
			for _, q := range []Request{{Action: ActionResume, ID: m.id, OperationID: uuid.NewString()},
				{Action: ActionRemove, ID: m.id}} {
				r := exchange(t, m.Service, q)
				if !r.Rejected {
					t.Fatalf("%s replied %+v", q.Action, r)
				}
				texts = append(texts, r.Error)
			}
			for _, text := range texts {
				if !strings.Contains(text, updateFirst) || strings.Contains(text, "sproozi rm") || strings.Contains(text, "damaged") {
					t.Fatalf("the advice is %q", text)
				}
			}
			if left, err := os.ReadFile(path); err != nil || !slices.Equal(left, newer) ||
				!slices.Equal(keptContent(t, m.Service), kept) || len(m.local.ended) != 0 {
				t.Fatalf("rm touched the session: %v", err)
			}

			// The newer release reads in it what this one wrote.
			if err = testutil.WriteFile(path, ours, 0o600); err != nil {
				t.Fatal(err)
			}
			m.goesOn(t, test.state)
		})
	}
}

// goesOn checks that the machine's session id has lost nothing and clean-up isn't held.
func (m damagedMachine) goesOn(t *testing.T, state string) {
	t.Helper()
	if state != "running" {
		if digest := m.last(t, m.id); digest != "" {
			data, err := m.catalogArtifact(digest)
			if err != nil {
				t.Fatal(err)
			}
			m.local.artifact, m.local.digest = data, digest
		}
		if _, err := m.Resume(t.Context(), m.id, uuid.NewString(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Stop(t.Context(), m.id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	m.reclaim()
	if reason := m.held(); reason != "" {
		t.Fatalf("held by %s", reason)
	}
}

// rm leaves a session with a file that can't be opened, and once it can, the session
// goes on.
func TestAnUnopenableFileIsKept(t *testing.T) {
	t.Parallel()
	m := newDamagedMachine(t, "stopped")
	path := m.file("sessions", m.id+".json")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil {
		_ = f.Close()
		t.Skip("this system opens a file without permissions")
	}
	m.reclaim()
	if next := m.listed(t, m.id, m.id+".json"); next != "" {
		t.Fatalf("the way out is %q", next)
	}
	r := exchange(t, m.Service, Request{Action: ActionRemove, ID: m.id})
	if !r.Rejected || !strings.Contains(r.Error, "correct that, then try again") || strings.Contains(r.Error, "sproozi rm") {
		t.Fatalf("rm replied %+v", r)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	m.goesOn(t, "stopped")
}

// A file the system won't read just now may be whole, so rm doesn't delete it.
func TestAnUnreadableFileIsNotRemoved(t *testing.T) {
	t.Parallel()
	d := &damage{id: uuid.NewString(), path: "journal/x.json", err: &os.PathError{Op: "open", Path: "x", Err: syscall.EMFILE}}
	if d.next() != "" || d.status().Next != "" || !strings.Contains(d.text(), "try again") {
		t.Fatalf("%+v: %s", d.status(), d.text())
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
