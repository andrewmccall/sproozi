package docker

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A placement opens with a higher limit although a visit is recorded under the
// earlier one, its stop saves the work, and a new visit starts from it.
func TestAVisitStopsUnderARaisedLimit(t *testing.T) {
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
	if refused, ok := errors.AsType[*session.StartRefused](err); !ok || !refused.Here ||
		!strings.Contains(err.Error(), "local.maxCheckpointBytes") || !strings.Contains(err.Error(), "up to 64 MiB") {
		t.Fatalf("prepare: %v", err)
	}
	// At the highest limit, nothing here can be raised.
	small.MaxCheckpointBytes = 64 << 20
	if reason := checkpointRefusal(65<<20, small.MaxCheckpointBytes).Reason; strings.Contains(reason, "raise") ||
		!strings.Contains(reason, "the most this machine can take") {
		t.Fatalf("refusal at the highest limit: %s", reason)
	}
}

// A session that holds more than this machine's volume is refused before anything is
// made for it, naming the setting, although its file is within the checkpoint limit.
func TestPrepareRefusesASessionLargerThanTheVolumeByName(t *testing.T) {
	t.Parallel()
	small := fixtureConfig()
	data := paddedArtifact(t, fixtureThread, int(small.VolumeBytes), 2*small.VolumeBytes)
	if int64(len(data)) > small.MaxCheckpointBytes {
		t.Fatalf("the fixture packs to %d bytes", len(data))
	}
	f := newFakeDocker()
	p := openFixtureWith(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f}, small)
	_, err := p.Prepare(t.Context(), fixtureLaunch(t, data), data)
	refused, ok := errors.AsType[*session.StartRefused](err)
	if !ok || !refused.Here || !strings.Contains(err.Error(), "more than the 64.0 MiB that local.volumeBytes gives") ||
		!strings.Contains(err.Error(), "MiB of room once restored") || !strings.Contains(err.Error(), "up to 4 GiB") {
		t.Fatalf("prepare: %v", err)
	}
	if len(f.containers) != 0 || len(f.volumes) != 0 {
		t.Fatalf("made %d containers and %d volumes", len(f.containers), len(f.volumes))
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

// A restore's files are in the volume's memory, which counts as the helper's: it has
// room for a volume of them beside its own work. The holder only holds the volume.
func TestTheHelperHasMemoryForAVolumeOfFiles(t *testing.T) {
	t.Parallel()
	f := newFakeDocker()
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	r := placementRecord{Execution: "spz-" + strings.Repeat("a", 32), Launch: fixtureLaunch(t, fixtureArtifact(t))}
	if got, want := p.spec(r, roleHelper).MemoryBytes, fixtureConfig().VolumeBytes+helperMemory; got != want {
		t.Errorf("the helper has %d bytes of memory, not %d", got, want)
	}
	if got, want := p.spec(r, roleHolder).MemoryBytes, fixtureConfig().HelperLimits.MemoryBytes; got != want {
		t.Errorf("the holder has %d bytes of memory, not %d", got, want)
	}
}
