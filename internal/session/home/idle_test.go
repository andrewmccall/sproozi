package home

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/google/uuid"
)

// Every state a session can be in either leaves the image free or names a
// command that, once it has run, does.
func TestImageUsesNameTheCommandThatFreesTheImage(t *testing.T) {
	t.Parallel()
	free := map[step]bool{stepImporting: true, stepCancelled: true}
	for row, fixture := range stateFixtures {
		t.Run(string(row), func(t *testing.T) {
			t.Parallel()
			s, id := fixture(t)
			uses := func() []ImageUse {
				status, err := s.Status(id)
				if err != nil {
					t.Fatal(err)
				}
				return ImageUses(s.config, []Status{status})
			}
			found := uses()
			if free[row] {
				if len(found) != 0 {
					t.Fatalf("a session that cannot run the image needs it: %+v", found)
				}
				return
			}
			if len(found) != 1 || found[0].ID != id {
				t.Fatalf("uses %+v", found)
			}
			if err := refusalOf(s, id, found[0].Command); err != nil {
				t.Fatalf("the service refuses the named command %s: %v", found[0].Command, err)
			}
		})
	}
}

// refusalOf is the service's refusal of the CLI command on session id.
func refusalOf(s *Service, id, command string) error {
	r, err := s.readCatalog(id)
	if err != nil {
		return err
	}
	return s.refuseIn(r, map[string]string{"rm": ActionRemove, "cancel": ActionCancel, "stop": ActionStop}[command])
}

// A session stopped in a cluster, or pulled from one, kept a conversation the
// cluster's image wrote, so it leaves this machine's image free; one running
// in a cluster needs only a stop, which keeps its work.
func TestSessionsFromAClusterLeaveTheImageFree(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	id := startedOn(t, s, repo, testRemote)
	status, err := s.Status(id)
	if err != nil {
		t.Fatal(err)
	}
	if uses := ImageUses(s.config, []Status{status}); len(uses) != 1 || uses[0].Command != "stop" {
		t.Fatalf("running in a cluster: %+v", uses)
	}
	if status, err = s.Stop(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if uses := ImageUses(s.config, []Status{status}); len(uses) != 0 {
		t.Fatalf("stopped in a cluster: %+v", uses)
	}
	pulled, local, source := importedFixture(t)
	status, err = pulled.Pull(t.Context(), source.export.ID, source.export.OperationID, testRemote)
	if err != nil {
		t.Fatal(err)
	}
	if uses := ImageUses(pulled.config, []Status{status}); len(uses) != 0 || status.Phase != string(PhaseRetained) {
		t.Fatalf("pulled (%s): %+v", status.Phase, uses)
	}
	// One this machine's image can't read is refused, and doesn't keep that image.
	local.refuse = &session.StartRefused{Reason: "it needs another image"}
	r := exchange(t, pulled, Request{Action: ActionResume, ID: status.ID, OperationID: uuid.NewString()})
	if !r.Rejected || !strings.Contains(r.Error, "it needs another image") || !strings.Contains(r.Error, "work kept") {
		t.Fatalf("refused resume: %+v", r)
	}
	if status, err = pulled.Status(status.ID); err != nil {
		t.Fatal(err)
	}
	if uses := ImageUses(pulled.config, []Status{status}); len(uses) != 0 || status.Phase != string(PhaseRetained) {
		t.Fatalf("refused here (%s): %+v", status.Phase, uses)
	}
	local.refuse = nil
	if status, err = pulled.Resume(t.Context(), status.ID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	if uses := ImageUses(pulled.config, []Status{status}); len(uses) != 1 || uses[0].Command != "cancel" {
		t.Fatalf("pulled and resumed here: %+v", uses)
	}
}

// A held directory lists its sessions without Docker, and is free again once
// closed.
func TestHoldIdleListsSessionsAndExcludesAService(t *testing.T) {
	t.Parallel()
	c := composedConfig(t)
	idle, err := HoldIdle(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if uses, unremoved, err := idle.ImageUses(); err != nil || len(uses)+unremoved != 0 {
		t.Fatalf("empty directory: %+v %d %v", uses, unremoved, err)
	}
	if _, err = Open(c, nil); err == nil || err.Error() != anotherDaemon(c.Directory).Error() {
		t.Fatalf("a service opened a held directory: %v", err)
	}
	if err = idle.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	brief, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err = HoldIdle(brief, c); err == nil || err.Error() != anotherDaemon(c.Directory).Error() {
		t.Fatalf("a served directory was held: %v", err)
	}
	// A service that is exiting gives the directory up a moment later.
	closed := make(chan error, 1)
	time.AfterFunc(200*time.Millisecond, func() { closed <- s.Close() })
	if idle, err = HoldIdle(t.Context(), c); err != nil {
		t.Fatalf("the directory of an exiting service: %v", err)
	}
	if err = errors.Join(<-closed, idle.Close()); err != nil {
		t.Fatal(err)
	}
}
