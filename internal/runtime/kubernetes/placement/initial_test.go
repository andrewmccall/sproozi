package placement

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	runtimekube "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	initialFixtureTask = "Fix the fixture"
	fixtureRemote      = "remote"
)

// initialWorkspaces holds the workspace of each checkpoint, by its digest: many
// visits start from the same one, so it is made once.
var initialWorkspaces sync.Map

func initialWorkspace(t *testing.T, data []byte) []byte {
	t.Helper()
	build := sync.OnceValues(func() ([]byte, error) {
		repo, err := savedsession.Restore(t.Context(), data, filepath.Join(testutil.PrivateDir(t), "session"), fixtureMax)
		if err != nil {
			return nil, err
		}
		return checkpoint.CaptureLocal(t.Context(), repo, nil, fixtureMax, fixtureMax)
	})
	found, _ := initialWorkspaces.LoadOrStore(sha256.Sum256(data), build)
	artifact, err := found.(func() ([]byte, error))()
	if err != nil {
		t.Fatal(err)
	}
	return slices.Clone(artifact)
}

func TestFreshRemoteWorkspaceStopsWithActualUUIDAndImmutableReceipt(t *testing.T) {
	t.Parallel()
	p, kube, e, l, checkpointData := setup(t)
	l.ThreadID, l.CheckpointDigest, l.Task = "", "", initialFixtureTask
	e.initial = initialWorkspace(t, checkpointData)
	i, err := p.Prepare(t.Context(), l, e.initial)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := p.Prepare(t.Context(), l, e.initial)
	if err != nil || retry != i {
		t.Fatal("prepared creation retry", retry, err)
	}
	observation, err := p.Inspect(t.Context(), l)
	if err != nil || observation.State != session.PlacementPrepared {
		t.Fatal("initial preparation", observation, err)
	}
	var run api.AgentRun
	if err = kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: runName(l)}, &run); err != nil {
		t.Fatal(err)
	}
	if run.Spec.Task != initialFixtureTask {
		t.Fatalf("submitted task lost: %q", run.Spec.Task)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal("active activation retry", err)
	}
	observation, err = p.Inspect(t.Context(), l)
	if err != nil || observation.State != session.PlacementActive {
		t.Fatal("initial active observation", observation, err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.ThreadID != fixtureThread || stopped.Launch.Task != initialFixtureTask || !stopped.ActualStopped || stopped.Receipt == nil || string(stopped.Checkpoint) != string(checkpointData) {
		t.Fatalf("incomplete initial result: %+v", stopped)
	}
	if !session.SameLaunch(stopped.Launch, l) || !session.SameLaunch(stopped.Receipt.Launch, l) {
		t.Fatalf("binding rewrote the immutable launch: %+v", stopped.Launch)
	}
	retry, err = p.Prepare(t.Context(), l, e.initial)
	if err != nil || retry != i {
		t.Fatal("stopped creation retry", retry, err)
	}
	repeated, err := p.Stop(t.Context(), l, i)
	if err != nil || repeated.CheckpointDigest != stopped.CheckpointDigest || repeated.ThreadID != fixtureThread || e.finishes != 1 {
		t.Fatal("original launch replay failed", repeated, err)
	}
	rewritten := l
	rewritten.ThreadID = fixtureThread
	if _, err = p.Inspect(t.Context(), rewritten); err == nil {
		t.Fatal("a launch rewritten with the bound thread was accepted")
	}
	changed := l
	changed.Task = "A different task"
	if _, err = p.Inspect(t.Context(), changed); err == nil {
		t.Fatal("changed initial task accepted")
	}
	if _, err = p.Prepare(t.Context(), l, append(e.initial, ' ')); err == nil {
		t.Fatal("changed initial workspace accepted")
	}
}

func TestInitialUnknownTurnCannotSealOrCapture(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	l.ThreadID, l.CheckpointDigest, l.Task = "", "", initialFixtureTask
	e.initial = initialWorkspace(t, data)
	i, err := p.Prepare(t.Context(), l, e.initial)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	e.failQuiesce = true
	if _, err = p.Stop(t.Context(), l, i); err == nil {
		t.Fatal("unknown turn accepted")
	}
	local, record, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	if local.OutputDigest != "" || local.WriterFenced || record.Phase != registry.Active || record.Receipt != nil || e.finishes != 0 {
		t.Fatalf("unknown turn released execution: %+v %+v", local, record)
	}
}

// A Claude Code first visit carries its task to the AgentRun, as Codex does;
// the supervisor binds completion to the task's prompt.
func TestInitialClaudeTaskReachesTheRun(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setupKind(t, harness.NativeClaude)
	l = freshLaunch(t, e, l, data, initialFixtureTask)
	if _, err := p.Prepare(context.Background(), l, e.initial); err != nil {
		t.Fatal(err)
	}
	var run api.AgentRun
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: runName(l)}, &run); err != nil {
		t.Fatal(err)
	}
	if run.Spec.Task != initialFixtureTask {
		t.Fatalf("submitted Claude task lost: %q", run.Spec.Task)
	}
}

func TestInitialTaskRejectsUnsupportedHarness(t *testing.T) {
	t.Parallel()
	p := &Placement{config: Config{Harness: harness.NativeCopilot, Name: fixtureRemote, InstructionDigest: "digest"}}
	l := session.Launch{Harness: harness.NativeCopilot, ExecutionID: "00000000-0000-4000-8000-000000000001",
		OperationID: "00000000-0000-4000-8000-000000000002", AllocationID: "00000000-0000-4000-8000-000000000003",
		Epoch: 1, Placement: fixtureRemote, InstructionDigest: "digest",
		Allowances: map[string]session.Allowance{string(api.CapabilityModelInference): {}}}
	if err := p.validateInput(l, true); err != nil {
		t.Fatalf("fixture launch refused without a task: %v", err)
	}
	l.Task = "Task"
	var rejection *profile.Rejection
	if err := p.validateInput(l, true); !errors.As(err, &rejection) || rejection.Code != profile.CodeDenied {
		t.Fatalf("unproven Copilot task accepted: %v", err)
	}
}

// freshLaunch is a first visit from a Git workspace: no thread and no
// checkpoint, as the coordinator starts every first visit.
func freshLaunch(t *testing.T, e *protocolExecutor, l session.Launch, checkpointData []byte, task string) session.Launch {
	t.Helper()
	l.ThreadID, l.CheckpointDigest, l.Task = "", "", task
	e.initial = initialWorkspace(t, checkpointData)
	return l
}

// savesNoChat makes the helper save a visit of kind in which no chat began.
func (e *protocolExecutor) savesNoChat(t *testing.T, kind harness.NativeKind) {
	t.Helper()
	repo, err := savedsession.Restore(t.Context(), e.initial, filepath.Join(testutil.PrivateDir(t), "session"), fixtureMax)
	if err == nil {
		e.data, e.meta, err = savedsession.Capture(t.Context(), kind, testutil.PrivateDir(t), repo, "", nil, fixtureMax)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Prepare of a fresh launch registers the workspace, replays the same
// incarnation without a second Run, and refuses a different workspace for
// the same launch.
func TestPrepareOfFreshLaunchReplaysAndConflicts(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	l = freshLaunch(t, e, l, data, initialFixtureTask)
	i, err := p.Prepare(t.Context(), l, e.initial)
	if err != nil {
		t.Fatal(err)
	}
	_, prepared, err := p.retained(t.Context(), l)
	if err != nil || prepared.WorkspaceDigest == "" || prepared.Phase != registry.Prepared || !validIncarnation(i) {
		t.Fatalf("fresh preparation: %+v %v %+v", prepared, err, i)
	}
	if again, err := p.Prepare(t.Context(), l, e.initial); err != nil || again != i || kube.runCreates != 1 {
		t.Fatalf("fresh preparation replay: %+v %v runs %d", again, err, kube.runCreates)
	}
	_, err = p.Prepare(t.Context(), l, append(append([]byte(nil), e.initial...), ' '))
	var rejection *profile.Rejection
	if !errors.As(err, &rejection) || rejection.Code != profile.CodeConflict {
		t.Fatalf("changed initial workspace: %v", err)
	}
}

func validIncarnation(i session.Incarnation) bool {
	return idValid(i.ExecutionID) && i.ResourceUID != ""
}

// Two visits that nobody prompts: the second starts from the first one's saved session,
// which has no conversation, and stops as the first did.
func TestAResumedVisitWithoutAPromptStops(t *testing.T) {
	t.Parallel()
	for _, kind := range []harness.NativeKind{harness.NativeCodex, harness.NativeClaude} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			p, _, e, l, data := setupKind(t, kind)
			l = freshLaunch(t, e, l, data, "")
			l.Epoch = 1
			c, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_, err = c.Create(l, e.initial, "")
			if err == nil {
				_, err = c.Recover(t.Context(), l.ExecutionID)
			}
			if err != nil {
				t.Fatal(err)
			}
			e.turnless = true
			e.savesNoChat(t, kind)
			if _, err = c.Finalize(t.Context(), l.ExecutionID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			e.state = harness.NativePrepared
			if _, err = c.Move(t.Context(), l.ExecutionID, uuid.NewString(), l.Placement); err != nil {
				t.Fatal(err)
			}
			if r, err := c.Finalize(t.Context(), l.ExecutionID, uuid.NewString()); err != nil {
				t.Errorf("the second stop: %s, %v", r.Phase, err)
			}
		})
	}
}

// Its files are saved without a conversation.
func TestTurnlessFirstVisitStopsWithoutConversation(t *testing.T) {
	t.Parallel()
	for _, kind := range []harness.NativeKind{harness.NativeCodex, harness.NativeClaude} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			p, kube, e, l, data := setupKind(t, kind)
			l = freshLaunch(t, e, l, data, "")
			i, err := p.Prepare(t.Context(), l, e.initial)
			if err != nil {
				t.Fatal(err)
			}
			if err = p.Activate(t.Context(), l, i); err != nil {
				t.Fatal(err)
			}
			e.turnless = true
			e.savesNoChat(t, kind)
			stopped, err := p.Stop(t.Context(), l, i)
			if err != nil {
				t.Fatal(err)
			}
			if stopped.Receipt == nil {
				t.Fatalf("turnless stop has no sealed receipt: %+v", stopped)
			}
			usage, ok := stopped.Receipt.Usage[string(api.CapabilityModelInference)]
			if !stopped.ActualStopped || !ok || stopped.ThreadID != "" || stopped.CheckpointDigest != e.meta.SHA256 || stopped.Incarnation != i {
				t.Fatalf("turnless stop: %+v", stopped)
			}
			if usage.Units != 0 || slices.Contains(e.captureArgs, "--thread") || e.finishes != 1 {
				t.Fatalf("turnless stop usage %+v, capture %v, finishes %d", usage, e.captureArgs, e.finishes)
			}
			var pod corev1.Pod
			if err = kube.Get(t.Context(), client.ObjectKey{Namespace: runtimekube.AgentsNamespace, Name: runtimekube.RunName(types.UID(i.ExecutionID))}, &pod); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(pod.Finalizers, runtimekube.ManagedWriterFenceFinalizer) {
				t.Fatal("writer fence kept after the turnless stop")
			}
			repeated, err := p.Stop(t.Context(), l, i)
			if err != nil || !reflect.DeepEqual(repeated, stopped) {
				t.Fatalf("turnless stop replay: %+v %v", repeated, err)
			}
			observed, err := p.Inspect(t.Context(), l)
			if err != nil || observed.State != session.PlacementStopped || observed.Stopped == nil || !reflect.DeepEqual(*observed.Stopped, stopped) {
				t.Fatalf("turnless observation: %+v %v", observed, err)
			}
			aborted, err := p.Abort(t.Context(), l, i)
			if err != nil || aborted.State != session.PlacementStopped || !reflect.DeepEqual(*aborted.Stopped, stopped) {
				t.Fatalf("abort after turnless stop: %+v %v", aborted, err)
			}
		})
	}
}
