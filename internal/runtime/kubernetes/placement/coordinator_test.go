package placement

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// The coordinator starts a first visit on Kubernetes the way it starts every
// first visit: Create retains the Git workspace, Recover prepares and
// activates it through Prepare, and Finalize stops it. This drives the real
// coordinator over the real placement; only the cluster and the Pod's
// supervisor and helper are fixtures.
func TestCoordinatorRunsFirstKubernetesVisitFromWorkspace(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		kind     harness.NativeKind
		turnless bool
	}{
		{"codex conversation", harness.NativeCodex, false},
		{"codex turnless", harness.NativeCodex, true},
		{"claude conversation", harness.NativeClaude, false},
		{"claude turnless", harness.NativeClaude, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			p, kube, e, l, data := setupKind(t, test.kind)
			l = freshLaunch(t, e, l, data, "")
			l.Epoch = 1
			coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = coordinator.Close() })

			r, err := coordinator.Create(l, e.initial, "")
			if err != nil || r.Phase != session.PhasePreparing {
				t.Fatalf("create: %+v %v", r, err)
			}
			r, err = coordinator.Recover(t.Context(), l.ExecutionID)
			if err != nil || r.Phase != session.PhaseActive || r.Active == nil || kube.runCreates != 1 {
				t.Fatalf("recover: %+v %v", r, err)
			}

			if e.turnless = test.turnless; test.turnless {
				e.savesNoChat(t, test.kind)
			}
			finalize := uuid.NewString()
			r, err = coordinator.Finalize(t.Context(), l.ExecutionID, finalize)
			if err != nil || r.Phase != session.PhaseIdle || r.Active != nil || len(r.Visits) != 1 {
				t.Fatalf("finalize: %+v %v", r, err)
			}
			visit := r.Visits[0]
			if !visit.ActualStopped || visit.Receipt == nil || r.Operations[0].Incarnation == nil || visit.Incarnation != *r.Operations[0].Incarnation {
				t.Fatalf("finalized visit: %+v", visit)
			}
			if test.turnless {
				if r.ThreadID != "" || visit.CheckpointDigest != e.meta.SHA256 || r.Checkpoint.Metadata.SHA256 != e.meta.SHA256 {
					t.Fatalf("turnless visit kept a conversation: %+v", r)
				}
			} else if r.ThreadID != fixtureThread || visit.CheckpointDigest != e.meta.SHA256 || r.Checkpoint.Metadata.SHA256 != e.meta.SHA256 {
				t.Fatalf("conversation not kept: %+v", r)
			}
			if replay, err := coordinator.Finalize(t.Context(), l.ExecutionID, finalize); err != nil || replay.Phase != session.PhaseIdle || len(replay.Visits) != 1 {
				t.Fatalf("finalize replay: %+v %v", replay, err)
			}
		})
	}
}

// A Claude visit resumed from a checkpoint whose agent crashes keeps its new
// work and records the exit.
func TestCoordinatorKeepsTheWorkOfExitedResumedClaudeVisit(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setupKind(t, harness.NativeClaude)
	l.Epoch = 1
	coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	if _, err = coordinator.Create(l, data, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = coordinator.Recover(t.Context(), l.ExecutionID); err != nil {
		t.Fatal(err)
	}
	work, meta := cachedFixtureArtifact(t, harness.NativeClaude, "work of this visit\n")
	e.data = work
	endNative(t, p, kube, l, 1)
	r, err := coordinator.Finalize(t.Context(), l.ExecutionID, uuid.NewString())
	if err != nil || r.Phase != session.PhaseIdle || len(r.Visits) != 1 {
		t.Fatalf("finalize: %+v %v", r, err)
	}
	visit := r.Visits[0]
	if visit.Exit == nil || !visit.Exit.Failed() || r.ThreadID != fixtureThread ||
		r.Checkpoint.Metadata.SHA256 != meta.SHA256 {
		t.Fatalf("exited resumed Claude visit: %+v", r)
	}
}

// A fresh Claude first visit whose stop bound its conversation and answered
// that a turn is pending, and whose agent then exits by itself, finishes the
// pending stop with its conversation kept (ADR 0101).
func TestCoordinatorFinishesTurnPendingClaudeFirstVisitThatExited(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setupKind(t, harness.NativeClaude)
	l = freshLaunch(t, e, l, data, "")
	l.Epoch = 1
	coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	if _, err = coordinator.Create(l, e.initial, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = coordinator.Recover(t.Context(), l.ExecutionID); err != nil {
		t.Fatal(err)
	}
	e.pendingQuiesce = true
	finalize := uuid.NewString()
	if _, err = coordinator.Finalize(t.Context(), l.ExecutionID, finalize); !errors.Is(err, harness.ErrNativeTurnPending) {
		t.Fatalf("finalize with a turn running: %v", err)
	}
	endNative(t, p, kube, l, 0)
	e.logs = exitedReport(0, "")
	r, err := coordinator.Finalize(t.Context(), l.ExecutionID, finalize)
	if err != nil || r.Phase != session.PhaseIdle || len(r.Visits) != 1 {
		t.Fatalf("finalize: %v %v", r.Phase, err)
	}
	visit := r.Visits[0]
	if visit.Exit == nil || r.ThreadID != fixtureThread || visit.CheckpointDigest != e.meta.SHA256 {
		t.Fatalf("exited Claude first visit: exit %+v, thread %q, digest %q, captured %v",
			visit.Exit, r.ThreadID, visit.CheckpointDigest, e.captureArgs)
	}
}

// A fresh Claude first visit whose agent exits by itself, such as on /exit,
// is stopped through the ordinary stop and keeps the conversation its report
// names and the exit (ADR 0101).
func TestCoordinatorKeepsTheWorkOfExitedFreshClaudeVisit(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setupKind(t, harness.NativeClaude)
	l = freshLaunch(t, e, l, data, "")
	l.Epoch = 1
	coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	if _, err = coordinator.Create(l, e.initial, ""); err != nil {
		t.Fatal(err)
	}
	r, err := coordinator.Recover(t.Context(), l.ExecutionID)
	if err != nil || r.Active == nil {
		t.Fatalf("recover: %+v %v", r, err)
	}
	endNative(t, p, kube, l, 0)
	e.logs = []byte(harness.NativeExitReportPrefix + `{"code":0,"cause":"exited","thread":"` + fixtureThread + `"}` + "\n")
	if exited, err := p.Exited(t.Context(), r.Active.Launch, r.Active.Incarnation); err != nil || !exited {
		t.Fatalf("exit not noticed: %v %v", exited, err)
	}
	r, err = coordinator.Finalize(t.Context(), l.ExecutionID, uuid.NewString())
	if err != nil || r.Phase != session.PhaseIdle || len(r.Visits) != 1 {
		t.Fatalf("finalize: %+v %v", r, err)
	}
	visit := r.Visits[0]
	if visit.Exit == nil || visit.Exit.Failed() || r.ThreadID != fixtureThread || visit.CheckpointDigest != e.meta.SHA256 {
		t.Fatalf("exited Claude first visit: %+v", r)
	}
}
