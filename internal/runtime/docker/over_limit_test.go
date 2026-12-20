package docker

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	// Below the last limit, a checkpoint made under it could not be read, also
	// when the visits were made under this one or a lower one.
	for _, limit := range []int64{1 << 19, fixtureConfig().MaxCheckpointBytes, 2 << 20} {
		lower := fixtureConfig()
		lower.MaxCheckpointBytes = limit
		if _, err = OpenPlacement(dir, &Engine{execute: f.run}, lower, a); err == nil ||
			!strings.Contains(err.Error(), fmt.Sprintf("local.maxCheckpointBytes %d -> %d", 4<<20, limit)) {
			t.Fatalf("limit %d below the last: %v", limit, err)
		}
	}
	openFixtureWith(t, dir, f, a, raised)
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

// A stop whose capture would have no room says so before it ends the agent, and
// the next stop saves the work once there is room.
func TestStopWithoutRoomSavesOnceThereIs(t *testing.T) {
	t.Parallel()
	data, dir := fixtureArtifact(t), testutil.PrivateDir(t)
	f := newFakeDocker()
	f.capture, f.noRoom = data, true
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
	_, err = p.Stop(t.Context(), l, i)
	pending, held := errors.AsType[*harness.NativeTurnPending](err)
	if !held || !strings.Contains(pending.Waiting, "docker exec spz-") ||
		harness.NativeWaiting(pending.Waiting) != pending.Waiting {
		t.Fatalf("stop without room: %v", err)
	}
	if c := f.containers[i.ResourceUID]; !c.State.Running || c.nativeState == harness.NativeStopped {
		t.Fatalf("the held stop ended the agent: %+v", c.State)
	}
	f.noRoom = false
	if stopped, err := p.Stop(t.Context(), l, i); err != nil || !bytes.Equal(stopped.Checkpoint, data) || stopped.Exit != nil {
		t.Fatalf("stop with room: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
}

// A session that grew in a cluster with a higher limit is refused here for good,
// naming the setting, so its move ends with the work kept.
func TestPrepareRefusesACheckpointOverTheLimitByName(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	small := fixtureConfig()
	small.MaxCheckpointBytes = int64(len(data)) - 1
	f := newFakeDocker()
	p := openFixtureWith(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f}, small)
	_, err := p.Prepare(t.Context(), fixtureLaunch(t, data), data)
	if !errors.Is(err, session.ErrStartRefused) || !strings.Contains(err.Error(), "local.maxCheckpointBytes") {
		t.Fatalf("prepare: %v", err)
	}
}

// A stop saves the work although the placement is full, because its agent has
// ended. The next visit is refused, naming the setting.
func TestAFullPlacementKeepsNoVisitFromStopping(t *testing.T) {
	t.Parallel()
	data, dir := fixtureArtifact(t), testutil.PrivateDir(t)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, dir, f, &fakeAuthority{engine: f})
	l := fixtureLaunch(t, data)
	i, err := p.Prepare(t.Context(), l, data)
	if err == nil {
		err = p.Activate(t.Context(), l, i)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = testutil.WriteFile(filepath.Join(dir, "padding"), make([]byte, fixtureConfig().RetainedBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !bytes.Equal(stopped.Checkpoint, data) {
		t.Fatalf("stop: digest %q: %v", stopped.CheckpointDigest, err)
	}
	next := fixtureLaunch(t, data)
	next.OperationID, next.AllocationID, next.Epoch = "20000000-0000-4000-8000-00000000000a",
		"30000000-0000-4000-8000-00000000000a", l.Epoch+1
	if _, err = p.Prepare(t.Context(), next, data); !errors.Is(err, session.ErrStartRefused) ||
		!strings.Contains(err.Error(), "local.retainedBytes") {
		t.Fatalf("prepare: %v", err)
	}
}

func TestADamagedStorageLimitsFileIsNamed(t *testing.T) {
	t.Parallel()
	dir, f := testutil.PrivateDir(t), newFakeDocker()
	a := &fakeAuthority{engine: f}
	if err := openFixture(t, dir, f, a).Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, storageLimitsFile)
	if err := testutil.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	raised := fixtureConfig()
	raised.MaxCheckpointBytes = 4 << 20
	if _, err := OpenPlacement(dir, &Engine{execute: f.run}, raised, a); err == nil ||
		!strings.Contains(err.Error(), filepath.Join(filepath.Base(dir), storageLimitsFile)) ||
		!strings.Contains(err.Error(), "local.maxCheckpointBytes") {
		t.Fatalf("open: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	openFixtureWith(t, dir, f, a, raised)
}
