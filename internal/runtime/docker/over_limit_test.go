package docker

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Work that only a higher limit saves holds its stop while the agent still
// runs. The placement opens with that limit although the visit is recorded under
// the earlier one, the next stop saves the work, and a new visit starts from it.
func TestStopOverTheLimitSavesOnceTheLimitIsRaised(t *testing.T) {
	t.Parallel()
	data, dir := fixtureArtifact(t), testutil.PrivateDir(t)
	f := newFakeDocker()
	f.capture = data
	a := &fakeAuthority{engine: f}
	p := openFixture(t, dir, f, a)
	l := fixtureLaunch(t, data)
	i, err := p.Prepare(t.Context(), l, data)
	if err == nil {
		err = p.Activate(t.Context(), l, i)
	}
	if err != nil {
		t.Fatal(err)
	}
	f.needs = 3 << 20
	_, err = p.Stop(t.Context(), l, i)
	pending, held := errors.AsType[*harness.NativeTurnPending](err)
	if !held || pending.Waiting != overLimit || harness.NativeWaiting(overLimit) != overLimit {
		t.Fatalf("stop over the limit: %v", err)
	}
	if c := f.containers[i.ResourceUID]; !c.State.Running || c.nativeState == harness.NativeStopped {
		t.Fatalf("the held stop ended the agent: %+v", c.State)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}

	other := fixtureConfig()
	other.MaxCheckpointBytes, other.RetainedBytes, other.GatewayPort = 4<<20, 16<<20, 8845
	if _, err = OpenPlacement(dir, &Engine{execute: f.run}, other, a); err == nil ||
		!strings.Contains(err.Error(), "local.gatewayPort") {
		t.Fatalf("another setting changed with the limit: %v", err)
	}
	raised := fixtureConfig()
	raised.MaxCheckpointBytes, raised.RetainedBytes = 4<<20, 16<<20
	p = openFixtureWith(t, dir, f, a, raised)
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !bytes.Equal(stopped.Checkpoint, data) || stopped.Exit != nil {
		t.Fatalf("stop under the raised limit: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
	next := fixtureLaunch(t, data)
	next.OperationID, next.AllocationID, next.Epoch = "20000000-0000-4000-8000-00000000000a",
		"30000000-0000-4000-8000-00000000000a", l.Epoch+1
	if _, err = p.Prepare(t.Context(), next, data); err != nil {
		t.Fatalf("resume under the raised limit: %v", err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenPlacement(dir, &Engine{execute: f.run}, func() PlacementConfig {
		lower := fixtureConfig()
		lower.MaxCheckpointBytes = 1 << 19
		return lower
	}(), a); err == nil || !strings.Contains(err.Error(), "local.maxCheckpointBytes") {
		t.Fatalf("a limit below the one the visits were made under: %v", err)
	}
}

// Work that no limit saves ends the session: the stop says that the
// conversation is lost, and a repeated stop says the same.
func TestStopOfWorkThatNoLimitSavesEndsWithTheLossReported(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	l := fixtureLaunch(t, data)
	l.Deadline = time.Now().UTC().Add(time.Hour)
	i, err := p.Prepare(t.Context(), l, data)
	if err == nil {
		err = p.Activate(t.Context(), l, i)
	}
	if err != nil {
		t.Fatal(err)
	}
	f.needs = session.MaxRaisedCheckpointBytes + 1
	for range 2 {
		stopped, err := p.Stop(t.Context(), l, i)
		if err != nil || stopped.CheckpointDigest != "" || !stopped.Exit.Stopped() || !stopped.Exit.Failed() ||
			stopped.Exit.Lost != session.LostAll {
			t.Fatalf("stop: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
		}
	}
}
