package placement

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
)

// Work that only a higher maxCheckpointBytes saves holds its stop while the
// agent still runs. An executor started again with that limit saves it.
func TestStopOverTheLimitSavesOnceTheAdministratorRaisesIt(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	i := activeVisit(t, p, l, data)
	var commands []string
	e.onCommand = func(command string) error { commands = append(commands, command); return nil }
	e.needs = fixtureMax + 1
	_, err := p.Stop(t.Context(), l, i)
	pending, held := errors.AsType[*harness.NativeTurnPending](err)
	if !held || pending.Waiting != overLimit || harness.NativeWaiting(overLimit) != overLimit {
		t.Fatalf("stop over the limit: %v", err)
	}
	if slices.Contains(commands, string(harness.NativeQuiesce)) || e.captures != 0 {
		t.Fatalf("the held stop ended the agent: %v", commands)
	}

	raised := p.config
	raised.MaxCheckpointBytes = 4 * fixtureMax
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	// A process that another test forks holds the closed lock until it execs.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p, err = Open(raised); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = p.Close() })
	p.exec = e
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || stopped.CheckpointDigest == "" || stopped.Exit != nil {
		t.Fatalf("stop under the raised limit: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
}

// Work that no limit saves, and a helper that is killed each time it captures,
// end the session: the stop says that the conversation is lost.
func TestStopThatCannotSaveEndsWithTheLossReported(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*protocolExecutor){
		"too large":     func(e *protocolExecutor) { e.needs = session.MaxRaisedCheckpointBytes + 1 },
		"helper killed": func(e *protocolExecutor) { e.captureExit = 137 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _, e, l, data := setup(t)
			i := activeVisit(t, p, l, data)
			set(e)
			for range 2 {
				stopped, err := p.Stop(t.Context(), l, i)
				if err != nil || stopped.CheckpointDigest != l.CheckpointDigest || !stopped.Exit.Stopped() || stopped.Exit.Lost != session.LostAll {
					t.Fatalf("stop: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
				}
			}
		})
	}
}

// A stop whose capture would have no room says so before it ends the agent, and
// the next stop saves the work once there is room.
func TestStopWithoutRoomSavesOnceThereIs(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	i := activeVisit(t, p, l, data)
	e.noRoom = true
	_, err := p.Stop(t.Context(), l, i)
	pending, held := errors.AsType[*harness.NativeTurnPending](err)
	if !held || !strings.HasPrefix(pending.Waiting, "room to copy the Git history: ") ||
		harness.NativeWaiting(pending.Waiting) != pending.Waiting || e.captures != 0 {
		t.Fatalf("stop without room: %v", err)
	}
	e.noRoom = false
	if stopped, err := p.Stop(t.Context(), l, i); err != nil || stopped.CheckpointDigest == "" || stopped.Exit != nil {
		t.Fatalf("stop with room: digest %q exit %+v: %v", stopped.CheckpointDigest, stopped.Exit, err)
	}
}
