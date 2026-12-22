package docker

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// visitNames lists the files the placement keeps of visits.
func visitNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if name := entry.Name(); name != placementConfigFile && name != "owner.lock" {
			names = append(names, name)
		}
	}
	return names
}

func closedTo(closed bool, err error) func(session.Launch) (bool, error) {
	return func(session.Launch) (bool, error) { return closed, err }
}

// A visit's files stay until its execution's journal has stored what its stop
// kept, wherever the service stops, and the journal never misses them after.
func TestPruneKeepsAVisitUntilItsJournalIsDoneWithIt(t *testing.T) {
	t.Parallel()
	data, dir := fixtureArtifact(t), testutil.PrivateDir(t)
	f := newFakeDocker()
	f.capture = data
	if err := testutil.Mkdir(filepath.Join(dir, "docker"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &fakeAuthority{engine: f}
	p := openFixture(t, filepath.Join(dir, "docker"), f, a)
	open := func() *session.Coordinator {
		c, err := session.Open(filepath.Join(dir, "journal"), map[string]session.Placement{localVolumeDriver: p}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	c, l := open(), fixtureLaunch(t, data)
	stays := func(when string) {
		t.Helper()
		before := visitNames(t, p.dir)
		if err := p.Prune(c.VisitClosed); err != nil || !slices.Equal(visitNames(t, p.dir), before) {
			t.Fatalf("%s: prune left %v of %v: %v", when, visitNames(t, p.dir), before, err)
		}
	}
	if _, err := c.Create(l, data, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), l, data); err != nil {
		t.Fatal(err)
	}
	stays("prepared, and the journal not told")
	r, err := c.Recover(t.Context(), l.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	stays("active")
	if _, err = p.Stop(t.Context(), r.Active.Launch, r.Active.Incarnation); err != nil {
		t.Fatal(err)
	}
	if names := visitNames(t, p.dir); len(names) != 3 {
		t.Fatalf("a stopped visit keeps %v", names)
	}
	stays("stopped, and the journal not told")
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c = open()
	stays("the same after a restart")
	stop := uuid.NewString()
	if r, err = c.Finalize(t.Context(), l.ExecutionID, stop); err != nil || r.Phase != session.PhaseIdle {
		t.Fatalf("stop: %s %v", r.Phase, err)
	}
	if err = p.Prune(c.VisitClosed); err != nil || len(visitNames(t, p.dir)) != 0 {
		t.Fatalf("prune left %v: %v", visitNames(t, p.dir), err)
	}
	if kept, err := c.Checkpoint(l.ExecutionID); err != nil || !bytes.Equal(kept, data) {
		t.Fatalf("checkpoint after the prune: %v", err)
	}
	if again, err := c.Finalize(t.Context(), l.ExecutionID, stop); err != nil || again.Phase != session.PhaseIdle {
		t.Fatalf("repeated stop: %s %v", again.Phase, err)
	}
	a.revoked = false
	if r, err = c.Move(t.Context(), l.ExecutionID, uuid.NewString(), localVolumeDriver); err != nil || r.Phase != session.PhaseActive {
		t.Fatalf("the next visit: %s %v", r.Phase, err)
	}
	stays("the next visit active")
}

// A prune that ends after any of its steps is finished by the next, and so is
// what a preparation, or a stop, left before its record named it.
func TestAnInterruptedPruneIsFinishedByTheNext(t *testing.T) {
	t.Parallel()
	for _, lost := range []string{"", ".input", ".input out-", ".json", ".json .input", ".json out-"} {
		t.Run(lost, func(t *testing.T) {
			t.Parallel()
			dir := testutil.PrivateDir(t)
			p, f, a, l, i := activeFixture(t, dir)
			if _, err := p.Stop(t.Context(), l, i); err != nil {
				t.Fatal(err)
			}
			for _, name := range visitNames(t, dir) {
				for part := range strings.FieldsSeq(lost) {
					if strings.Contains(name, part) {
						if err := os.Remove(filepath.Join(dir, name)); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			p = openFixture(t, dir, f, a)
			for range 2 {
				if err := p.Prune(closedTo(true, nil)); err != nil || len(visitNames(t, dir)) != 0 {
					t.Fatalf("prune left %v: %v", visitNames(t, dir), err)
				}
			}
		})
	}
}

// What may still be needed, or can't be judged, stays and is named; it keeps no
// other visit's files from going.
func TestPruneKeepsWhatItCannotJudge(t *testing.T) {
	t.Parallel()
	dir := testutil.PrivateDir(t)
	p, _, _, l, i := activeFixture(t, dir)
	if _, err := p.Stop(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	ended := visitNames(t, dir)
	stays := func(when, want string, closed func(session.Launch) (bool, error)) {
		t.Helper()
		err := p.Prune(closed)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: %v, want %q", when, err, want)
		}
		for _, name := range ended {
			if !slices.Contains(visitNames(t, dir), name) {
				t.Fatalf("%s: %s is gone", when, name)
			}
		}
	}
	stays("the journal still names it", "", closedTo(false, nil))
	stays("the journal can't be read", l.ExecutionID, closedTo(true, errors.New("journal damaged")))

	// Another visit of the conversation may be about to record the same file.
	r, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	other := r
	other.Launch.OperationID = uuid.NewString()
	other.Execution = "spz-" + operationKey(other.Launch)[:32]
	other.Phase, other.Removing, other.Removed = phaseStopping, false, false
	other.Receipt, other.CheckpointDigest, other.Kept = nil, "", 0
	if err = p.save(other); err != nil {
		t.Fatal(err)
	}
	stays("a stop of the conversation runs", "", closedTo(true, nil))

	// The other record no longer reads, and names no file of this one.
	record := operationKey(other.Launch) + ".json"
	if err = testutil.WriteFile(filepath.Join(dir, record), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	loose := "out-" + strings.Repeat("f", 64) + ".checkpoint"
	for _, name := range []string{loose, operationKey(other.Launch) + ".input"} {
		if err = testutil.WriteFile(filepath.Join(dir, name), []byte("work"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err = p.Prune(closedTo(true, nil)); err == nil || !strings.Contains(err.Error(), filepath.Join(p.dir, record)) {
		t.Fatalf("a damaged record isn't named: %v", err)
	}
	if left := visitNames(t, dir); !slices.Equal(left, slices.Sorted(slices.Values([]string{loose, record,
		operationKey(other.Launch) + ".input"}))) {
		t.Fatalf("beside a damaged record the prune left %v", left)
	}

	// One whose containers are still there keeps its record for their removal.
	p2, f2, _, l2, i2 := activeFixture(t, testutil.PrivateDir(t))
	f2.failRemove = true
	if _, err = p2.Stop(t.Context(), l2, i2); err != nil {
		t.Fatal(err)
	}
	if err = p2.Prune(closedTo(true, nil)); err != nil || len(visitNames(t, p2.dir)) != 3 {
		t.Fatalf("containers not removed: prune left %v: %v", visitNames(t, p2.dir), err)
	}
}

// What can't be deleted stays with its record and is named, and everything else
// goes.
func TestAnUndeletableFileStopsNoOtherFromGoing(t *testing.T) {
	t.Parallel()
	dir := testutil.PrivateDir(t)
	p, _, _, l, i := activeFixture(t, dir)
	if _, err := p.Stop(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	odd := []string{strings.Repeat("0", 64) + ".input", operationKey(l) + ".input"}
	if err := os.Remove(filepath.Join(dir, odd[1])); err != nil {
		t.Fatal(err)
	}
	for _, name := range odd {
		if err := testutil.MkdirAll(filepath.Join(dir, name, "full"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.RoomFor(1); err != nil {
		t.Fatalf("a directory is in the way of a resume: %v", err)
	}
	err := p.Prune(closedTo(true, nil))
	for _, name := range odd {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s isn't named: %v", name, err)
		}
	}
	want := slices.Sorted(slices.Values(append(odd, operationKey(l)+recordSuffix)))
	if left := visitNames(t, dir); !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
}

// However a visit ended, and also when the service died between its decision what
// to keep and the record of it, its files stay until the journal is done with it.
func TestPruneAfterEveryEnding(t *testing.T) {
	t.Parallel()
	quit := `{"code":0,"cause":"exited","thread":"` + interrupted.Thread + `"}`
	for name, test := range map[string]struct {
		first        bool
		report, kept string
		older, crash bool
	}{
		"quit":                          {report: quit, kept: ".checkpoint"},
		"quit, the service died":        {report: quit, kept: ".checkpoint", crash: true},
		"crashed":                       {report: `{"code":1,"cause":"exited","thread":"` + interrupted.Thread + `"}`, kept: ".checkpoint"},
		"files only":                    {first: true, report: `{"code":0,"cause":"exited","open":"none"}`, kept: ".checkpoint"},
		"files only, the service died":  {first: true, report: `{"code":0,"cause":"exited","open":"none"}`, kept: ".checkpoint", crash: true},
		"nothing kept":                  {report: deadlineReport, older: true},
		"nothing kept of a first visit": {first: true, report: deadlineReport, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newDeadlineVisit(t, harness.NativeClaude, test.first, test.report)
			if v.s.Older = test.older; test.older {
				v.past()
			}
			stays := func(when string, closed bool) {
				t.Helper()
				before := visitNames(t, v.p.dir)
				if err := v.p.Prune(closedTo(closed, nil)); err != nil || !slices.Equal(visitNames(t, v.p.dir), before) {
					t.Fatalf("%s: prune left %v of %v: %v", when, visitNames(t, v.p.dir), before, err)
				}
			}
			stays("ended, not stopped", true)
			if test.crash {
				v.crash(t)
				stays("decided, not recorded", true)
			}
			stopped := v.stop(t)
			stays("stopped, and the journal not told", false)
			kept := ""
			for _, name := range visitNames(t, v.p.dir) {
				if keptFile.MatchString(name) {
					kept += filepath.Ext(name)
				}
			}
			if kept != test.kept {
				t.Fatalf("the stop kept %q, want %q: %+v", kept, test.kept, stopped.Exit)
			}
			if err := v.p.Prune(closedTo(true, nil)); err != nil || len(visitNames(t, v.p.dir)) != 0 {
				t.Fatalf("prune left %v: %v", visitNames(t, v.p.dir), err)
			}
		})
	}
}

// An execution whose journal is lost is ended from the placement's own records: its
// visits stop and their containers go, and no other execution's do.
func TestEndVisitsNeedsNoJournal(t *testing.T) {
	t.Parallel()
	for _, activated := range []bool{true, false} {
		data := fixtureArtifact(t)
		f := newFakeDocker()
		f.capture = data
		p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
		l := fixtureLaunch(t, data)
		i, err := p.Prepare(t.Context(), l, data)
		if err == nil && activated {
			err = p.Activate(t.Context(), l, i)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !p.Runs(l.ExecutionID) || p.Runs(uuid.NewString()) {
			t.Fatal("what runs isn't told by its execution")
		}
		if err = p.EndVisits(t.Context(), uuid.NewString()); err != nil || len(f.containers) != 4 {
			t.Fatalf("another execution's end left %d containers: %v", len(f.containers), err)
		}
		for range 2 {
			if err = p.EndVisits(t.Context(), l.ExecutionID); err != nil {
				t.Fatal(err)
			}
			assertReleased(t, p, f, l)
		}
		if p.Runs(l.ExecutionID) {
			t.Fatal("an ended execution still runs")
		}
	}
}
