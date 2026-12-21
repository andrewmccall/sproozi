package docker

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// activeWithoutChat is an active visit that started from a saved session without a
// conversation, as after a first visit that nobody prompted.
func activeWithoutChat(t *testing.T) (*fakeDocker, *Placement, session.Launch, session.Incarnation) {
	t.Helper()
	data := filesOnly(t)
	l := fixtureLaunch(t, data)
	l.ThreadID = ""
	f := newFakeDocker()
	f.capture = fixtureArtifact(t)
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	return f, p, l, i
}

// A second visit that nobody prompted stops as the first did, with its files.
func TestAResumedVisitWithoutAPromptStops(t *testing.T) {
	t.Parallel()
	f, p, l, i := activeWithoutChat(t)
	f.turnless = true
	s, err := workspace.PrepareEmpty(t.Context(), testutil.PrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if f.capture, err = checkpoint.OfWorkspace(t.Context(), s, 1<<20); err != nil {
		t.Fatal(err)
	}
	f.capture = savedAs(t, f.capture, l.Harness)
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit != nil || stopped.ThreadID != "" || stopped.CheckpointDigest == "" {
		t.Fatalf("stopped %+v, %v", stopped, err)
	}
}

// An agent that was killed said nothing of its conversation. The one that was written
// last opens again, and nothing is called lost.
func TestAKilledAgentsConversationIsFound(t *testing.T) {
	t.Parallel()
	f, p, l, i := activeWithoutChat(t)
	c := f.containers[i.ResourceUID]
	c.State.Running, c.State.Pid, c.State.Status, c.State.ExitCode = false, 0, exitedStatus, 137
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit == nil || stopped.Exit.Lost != "" || stopped.Exit.Code != 137 || stopped.ThreadID != fixtureThread {
		t.Fatalf("stopped %+v (%+v), %v", stopped, stopped.Exit, err)
	}
	if !slices.ContainsFunc(f.calls, func(call string) bool {
		return strings.Contains(call, " capture ") && strings.Contains(call, "--newest")
	}) {
		t.Error("the helper was not asked for the newest conversation")
	}
}

// When the computer restarts, all of a visit's containers have ended. Its volume is
// still there, so a new helper saves its work, and its stop ends.
func TestAVisitWhoseContainersAllEndedStops(t *testing.T) {
	t.Parallel()
	f, p, l, i := activeWithoutChat(t)
	// What the helper saves of a visit with no conversation: its files.
	f.capture = filesOnly(t)
	for _, c := range f.containers {
		c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
	}
	if ended, err := p.Exited(t.Context(), l, i); err != nil || !ended {
		t.Fatalf("it ended: %v, %v", ended, err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit != nil && stopped.Exit.Lost != "" || stopped.CheckpointDigest == "" {
		t.Fatalf("stopped %+v (%+v), %v", stopped, stopped.Exit, err)
	}
}

// savedAs is a saved session of a workspace as kind's agent leaves it.
// filesOnly is a save of a workspace with no conversation.
func filesOnly(t *testing.T) []byte {
	t.Helper()
	s, err := workspace.PrepareEmpty(t.Context(), testutil.PrivateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data, err := checkpoint.OfWorkspace(t.Context(), s, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return savedAs(t, data, harness.NativeCodex)
}

func savedAs(t *testing.T, data []byte, kind harness.NativeKind) []byte {
	t.Helper()
	root := filepath.Join(testutil.PrivateDir(t), "session")
	repo, err := savedsession.Restore(t.Context(), data, root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := savedsession.Capture(t.Context(), kind, testutil.PrivateDir(t), repo, "", nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}
