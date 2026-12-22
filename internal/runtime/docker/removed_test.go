package docker

import (
	"maps"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

// prune removes the containers that have ended, as docker container prune does.
func (f *fakeDocker) prune() {
	maps.DeleteFunc(f.containers, func(_ string, c *fakeContainer) bool { return !c.State.Running })
}

// endAll ends every container, as a restart of the computer does.
func (f *fakeDocker) endAll() {
	for _, c := range f.containers {
		c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
	}
}

// A visit whose containers were removed stops and can be cancelled when this is the
// Docker that ran it. On any other, nothing shows that its agent has ended.
func TestAVisitWhoseContainersWereRemoved(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(*fakeDocker, session.Incarnation)
		// refused is in the error, and lost what the stop says is lost.
		refused string
		lost    session.Lost
	}{
		// The volume is still there but, as memory, empty.
		"all, as after a restart": {change: func(f *fakeDocker, _ session.Incarnation) { f.endAll(); f.prune() }, lost: session.LostAll},
		"the agent alone":         {change: func(f *fakeDocker, i session.Incarnation) { delete(f.containers, i.ResourceUID) }},
		"all and the volume": {change: func(f *fakeDocker, _ session.Incarnation) {
			f.endAll()
			f.prune()
			clear(f.volumes)
		}, lost: session.LostAll},
		"another Docker": {change: func(f *fakeDocker, _ session.Incarnation) {
			clear(f.containers)
			clear(f.volumes)
			f.daemon = "another-docker"
		}, refused: "Another Docker context"},
		"another volume of that name": {change: func(f *fakeDocker, _ session.Incarnation) {
			clear(f.containers)
			for _, v := range f.volumes {
				v["CreatedAt"] = "2026-10-12T12:00:00Z"
			}
		}, refused: "identity"},
		"a container that the visit did not start": {change: func(f *fakeDocker, i session.Incarnation) {
			c := f.containers[i.ResourceUID]
			delete(f.containers, i.ResourceUID)
			c.ID, c.Name = strings.Repeat("f", 64), "/someone's"
			f.containers[c.ID] = c
		}, refused: "none that it started"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, p, l, i := activeWithoutChat(t)
			test.change(f, i)
			ended, err := p.Exited(t.Context(), l, i)
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Errorf("it ended: %v, %v", ended, err)
				}
				if _, err = p.Stop(t.Context(), l, i); err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Errorf("stop: %v", err)
				}
				if _, err = p.Abort(t.Context(), l, i); err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Errorf("cancel: %v", err)
				}
				return
			}
			if err != nil || !ended {
				t.Errorf("it ended: %v, %v", ended, err)
			}
			stopped, err := p.Stop(t.Context(), l, i)
			if err != nil || stopped.Exit == nil || stopped.Exit.Lost != test.lost || (stopped.CheckpointDigest == "") != (test.lost != "") {
				t.Fatalf("stopped %+v (%+v), %v", stopped, stopped.Exit, err)
			}
			if len(f.containers)+len(f.volumes) != 0 {
				t.Errorf("left %d containers and %d volumes", len(f.containers), len(f.volumes))
			}
		})
		if test.refused == "" {
			t.Run(name+", cancelled", func(t *testing.T) {
				t.Parallel()
				f, p, l, i := activeWithoutChat(t)
				test.change(f, i)
				if o, err := p.Abort(t.Context(), l, i); err != nil || o.State != session.PlacementStopped {
					t.Errorf("cancelled %+v, %v", o, err)
				}
			})
		}
	}
}

// A record from before 0.4.0 doesn't say which Docker ran the visit, so only its volume can.
func TestRemovedContainersOfAnEarlierRecord(t *testing.T) {
	t.Parallel()
	for _, volume := range []bool{true, false} {
		f, p, l, i := activeWithoutChat(t)
		r, err := p.load(l)
		if err != nil {
			t.Fatal(err)
		}
		r.Daemon = ""
		if err = p.save(r); err != nil {
			t.Fatal(err)
		}
		f.endAll()
		f.prune()
		if !volume {
			clear(f.volumes)
		}
		if _, err = p.Stop(t.Context(), l, i); (err == nil) != volume {
			t.Errorf("volume %v: %v", volume, err)
		}
	}
}
