package docker

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// replacedUnrecorded leaves f as a service that died while it replaced the visit's
// container of role does: the recorded one is removed and its replacement made, but the
// record still names the one removed.
func replacedUnrecorded(t *testing.T, f *fakeDocker, role string) {
	t.Helper()
	for id, c := range f.containers {
		if strings.HasSuffix(c.Name, "-"+role) {
			delete(f.containers, id)
			replacement := *c
			replacement.ID = strings.Repeat("e", 64)
			replacement.State.Running, replacement.State.Status, replacement.State.Pid = false, "created", 0
			f.containers[replacement.ID] = &replacement
			return
		}
	}
	t.Fatalf("no %s container", role)
}

// A visit whose helper or holder was replaced, but whose record was not saved after,
// still stops and saves, and is still cancelled with nothing left behind.
func TestAReplacementTheRecordMissedIsTakenOver(t *testing.T) {
	t.Parallel()
	for _, role := range []string{roleHelper, roleHolder} {
		t.Run(role+" stop", func(t *testing.T) {
			t.Parallel()
			p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
			replacedUnrecorded(t, f, role)
			if s, err := p.Stop(t.Context(), l, i); err != nil || !s.ActualStopped || len(s.Checkpoint) == 0 {
				t.Fatalf("stop: %v", err)
			}
		})
		t.Run(role+" cancel", func(t *testing.T) {
			t.Parallel()
			p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
			replacedUnrecorded(t, f, role)
			if _, err := p.Abort(t.Context(), l, i); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			if len(f.containers) != 0 || len(f.volumes) != 0 {
				t.Fatalf("cancel left %d containers and %d volumes", len(f.containers), len(f.volumes))
			}
		})
	}
}

// A stop that its phase refuses records and starts no replacement it finds.
func TestARefusedStopTakesNoReplacementOver(t *testing.T) {
	t.Parallel()
	p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	r, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	recorded := r.Helper.ID
	r.Phase = phaseAborting
	if err = p.save(r); err != nil {
		t.Fatal(err)
	}
	replacedUnrecorded(t, f, roleHelper)
	if _, err = p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("an aborting visit was stopped")
	}
	if r, err = p.load(l); err != nil || r.Helper.ID != recorded {
		t.Fatalf("the refused stop recorded the replacement: %v", err)
	}
	if c := f.containers[strings.Repeat("e", 64)]; c == nil || c.State.Status != "created" {
		t.Fatal("the refused stop started the replacement")
	}
}

// A replacement that already ended is recorded but not started again: a container
// never starts again, and the stop replaces it as any that ended.
func TestAnEndedReplacementIsNotStartedAgain(t *testing.T) {
	t.Parallel()
	p, f, _, l, i := activeFixture(t, testutil.PrivateDir(t))
	replacedUnrecorded(t, f, roleHelper)
	ended := f.containers[strings.Repeat("e", 64)]
	ended.State.Status = "exited"
	if s, err := p.Stop(t.Context(), l, i); err != nil || !s.ActualStopped || len(s.Checkpoint) == 0 {
		t.Fatalf("stop: %v", err)
	}
	if started := f.started[strings.Repeat("e", 64)]; started != 0 {
		t.Fatalf("the ended replacement was started %d times", started)
	}
}
