package placement

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/controller"
	"github.com/andrewmccall/sproozi/internal/harness"
	runtimekube "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// expiredVisit is a resumed session, run by the real coordinator over the
// real placement, whose deadline has passed and whose run the real controller
// reconciles. Only the API server, the kubelet and the Pod's two processes
// are fixtures.
type expiredVisit struct {
	p           *Placement
	kube        *admissionClient
	e           *protocolExecutor
	l           session.Launch
	coordinator *session.Coordinator
}

func expireVisit(t *testing.T) expiredVisit {
	t.Helper()
	var v expiredVisit
	passDeadline(t, time.Second, func(ahead time.Duration) (time.Time, error) {
		var data []byte
		v.p, v.kube, v.e, v.l, data = setup(t)
		editFixture(t, v.kube, fixtureRuntimeName, &api.AgentRuntime{}, func(rt *api.AgentRuntime) {
			rt.Spec.GatewayEndpoint = "https://gateway.sproozi-system.svc:8443"
		})
		v.l.Epoch, v.l.Deadline = 1, time.Now().Add(ahead).UTC()
		var err error
		v.coordinator, err = session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"),
			map[string]session.Placement{v.l.Placement: v.p}, fixtureMax)
		if err != nil {
			return v.l.Deadline, err
		}
		t.Cleanup(func() { _ = v.coordinator.Close() })
		if _, err = v.coordinator.Create(v.l, data, ""); err != nil {
			return v.l.Deadline, err
		}
		r, err := v.coordinator.Recover(t.Context(), v.l.ExecutionID)
		if err == nil && r.Phase != session.PhaseActive {
			err = errors.New("visit did not start")
		}
		return v.l.Deadline, err
	})
	v.e.logs = []byte(harness.NativeExitReportPrefix + `{"code":137,"cause":"deadline","thread":"` + fixtureThread + `"}` + "\n")
	return v
}

// reconcile runs the real controller on the visit's run.
func (v expiredVisit) reconcile(t *testing.T) api.AgentRun {
	t.Helper()
	r := &controller.AgentRunReconciler{Client: v.kube, APIReader: v.kube,
		SandboxClient: runtimekube.NewPodSandboxClient(v.kube, v.kube)}
	key := client.ObjectKey{Namespace: fixtureNamespace, Name: runName(v.l)}
	for range 3 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	var run api.AgentRun
	if err := v.kube.Get(t.Context(), key, &run); err != nil {
		t.Fatal(err)
	}
	return run
}

// settle is the executor's exit sweep: it stops a visit seen to have ended.
func (v expiredVisit) settle(t *testing.T) (session.Record, error) {
	t.Helper()
	r, err := v.coordinator.Inspect(v.l.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	exited, err := v.p.Exited(t.Context(), r.Active.Launch, r.Active.Incarnation)
	if err != nil || !exited {
		t.Fatalf("the visit's end was not seen: %v %v", exited, err)
	}
	return v.coordinator.Finalize(t.Context(), v.l.ExecutionID, uuid.NewString())
}

// The controller reaches a session's deadline before the executor has saved
// its work. The run keeps its Pod until the stop has.
func TestControllerLeavesAnExpiredSessionsPodUntilItsWorkIsSaved(t *testing.T) {
	t.Parallel()
	v := expireVisit(t)
	if run := v.reconcile(t); run.Status.Phase != api.AgentRunPhaseRunning {
		t.Errorf("run at the deadline = %s, want Running until the work is saved", run.Status.Phase)
	} else {
		endNative(t, v.p, v.kube, v.l, 137)
	}
	v.reconcile(t)
	r, err := v.settle(t)
	if err != nil || r.Phase != session.PhaseIdle || len(r.Visits) != 1 {
		t.Fatalf("stop after the deadline: %+v %v", r, err)
	}
	if exit := r.Visits[0].Exit; v.e.captures != 1 || r.Checkpoint.Metadata.SHA256 != v.e.meta.SHA256 || exit == nil || !exit.Deadline {
		t.Fatalf("work not saved: %d captures, %+v", v.e.captures, r)
	}
	// The helper finished too, so the kubelet ends the Pod.
	v.visitPod(t, func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodFailed })
	if run := v.reconcile(t); run.Status.Phase != api.AgentRunPhaseSucceeded {
		t.Fatalf("run after the stop = %s: %+v", run.Status.Phase, run.Status.Conditions)
	}
}

// visitPod edits the status of the visit's Pod, as its kubelet reports it.
func (v expiredVisit) visitPod(t *testing.T, edit func(*corev1.Pod)) {
	t.Helper()
	_, r, err := v.p.retained(t.Context(), v.l)
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	key := client.ObjectKey{Namespace: runtimekube.AgentsNamespace, Name: runtimekube.RunName(types.UID(r.RunUID))}
	if err = v.kube.Get(t.Context(), key, &pod); err != nil {
		t.Fatal(err)
	}
	edit(&pod)
	if err = v.kube.Status().Update(t.Context(), &pod); err != nil {
		t.Fatal(err)
	}
}

// The sandbox ended before the executor saved anything, as at the hold's
// bound, or under a Pod an earlier controller built, whose helper ends at the
// deadline itself. The controller releases the run, and the session ends
// failed, says work is lost and keeps the checkpoint the visit started from.
func TestASessionWhoseSandboxEndedUnsavedEndsFailedAndResumable(t *testing.T) {
	t.Parallel()
	v := expireVisit(t)
	v.visitPod(t, func(pod *corev1.Pod) {
		helper := &pod.Status.ContainerStatuses[1]
		helper.State = fixtureTermination(helper.ContainerID, 1)
	})
	run := v.reconcile(t)
	if run.Status.Phase != api.AgentRunPhaseTimedOut || run.Status.Identity.SandboxName != "" {
		t.Fatalf("run whose helper ended = %+v, want it timed out and released", run.Status)
	}
	r, err := v.settle(t)
	if err != nil || r.Phase != session.PhaseIdle || len(r.Visits) != 1 {
		t.Fatalf("stop of a released run: %+v %v", r, err)
	}
	exit := r.Visits[0].Exit
	if !exit.Failed() || !strings.Contains(exit.Output, "is lost") || v.e.captures != 0 ||
		r.Checkpoint.Metadata.SHA256 != v.l.CheckpointDigest || r.Visits[0].Receipt == nil {
		t.Fatalf("lost work not reported: exit %+v, record %+v", exit, r)
	}
}

// A Pod that is gone with no proof that its agent ended proves no stop: the
// session says so instead of staying active.
func TestASessionWhosePodVanishedIsNotLeftActive(t *testing.T) {
	t.Parallel()
	v := expireVisit(t)
	v.visitPod(t, func(pod *corev1.Pod) {
		pod.Finalizers = nil
		if err := v.kube.Client.Update(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
	})
	_, r, err := v.p.retained(t.Context(), v.l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := v.p.exactPod(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err = v.kube.Client.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	record, err := v.settle(t)
	if err == nil || record.Phase != session.PhaseUnknownStop {
		t.Fatalf("stop of a vanished Pod: %s %v", record.Phase, err)
	}
}
