package controller_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/controller"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// sandboxStatusEnds says, for every SandboxStatus, whether the controller may
// treat the sandbox as stopped: end the run, process its exit, or revoke its
// containment. Only a successful read that found the Pod finished or missing
// qualifies. Pending, Running and Unknown mean the Pod may still be running,
// and "could not observe" is not an answer.
//
// To add a status, add it to AllSandboxStatuses and give it a row here.
var sandboxStatusEnds = map[k8sresources.SandboxStatus]bool{
	k8sresources.SandboxStatusPending:   false,
	k8sresources.SandboxStatusRunning:   false,
	k8sresources.SandboxStatusUnknown:   false,
	k8sresources.SandboxStatusSucceeded: true,
	k8sresources.SandboxStatusFailed:    true,
	k8sresources.SandboxStatusAbsent:    true,
}

// forEachSandboxStatus runs fn once per declared SandboxStatus and fails if a
// status has no row in sandboxStatusEnds.
func forEachSandboxStatus(t *testing.T, fn func(t *testing.T, status k8sresources.SandboxStatus, ends bool)) {
	t.Helper()
	for _, status := range k8sresources.AllSandboxStatuses {
		ends, ok := sandboxStatusEnds[status]
		if !ok {
			t.Errorf("SandboxStatus %q has no row in sandboxStatusEnds: add one saying whether the controller may treat it as stopped (only Succeeded, Failed and Absent end a run; an uncertain status must wait)", status)
			continue
		}
		t.Run(string(status), func(t *testing.T) { fn(t, status, ends) })
	}
	if len(sandboxStatusEnds) > len(k8sresources.AllSandboxStatuses) {
		t.Errorf("sandboxStatusEnds has %d rows for only %d statuses in AllSandboxStatuses: remove the row of a status that no longer exists", len(sandboxStatusEnds), len(k8sresources.AllSandboxStatuses))
	}
}

// ReconcileRelease revokes containment only once the sandbox is observed
// stopped or absent.
func TestSandboxStatusTableReconcileRelease(t *testing.T) {
	forEachSandboxStatus(t, func(t *testing.T, status k8sresources.SandboxStatus, ends bool) {
		ctx := context.Background()
		run := newRun("status-release")
		run.Status.Phase = sprooziv1alpha1.AgentRunPhaseCancelled
		name := k8sresources.RunName(run.UID)
		run.Status.Identity = sprooziv1alpha1.AgentRunIdentity{ServiceAccountName: name, SandboxName: name}
		labels := map[string]string{k8sresources.ManagedByLabel: k8sresources.ManagedByValue, k8sresources.RunUIDLabel: string(run.UID)}
		meta := metav1.ObjectMeta{Name: name, Namespace: k8sresources.AgentsNamespace, Labels: labels}
		np := &networkingv1.NetworkPolicy{ObjectMeta: *meta.DeepCopy()}
		sa := &corev1.ServiceAccount{ObjectMeta: *meta.DeepCopy()}
		c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(run, np, sa).Build()
		r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: &k8sresources.FakeSandboxClient{Status: status}}

		complete, err := r.ReconcileRelease(ctx, run)
		if err != nil {
			t.Fatalf("ReconcileRelease() error = %v", err)
		}
		if complete != ends {
			t.Fatalf("ReconcileRelease() complete = %v with sandbox %s, want %v", complete, status, ends)
		}
		for _, obj := range []client.Object{np, sa} {
			err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object))
			if gone := apierrors.IsNotFound(err); gone != ends {
				t.Fatalf("%T revoked = %v with sandbox %s, want %v (err %v)", obj, gone, status, ends, err)
			}
		}
	})
}

func reconcileOnce(t *testing.T, r *controller.AgentRunReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNS}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	return res
}

// handleRunning ends the run only for a stopped or missing sandbox.
func TestSandboxStatusTableHandleRunning(t *testing.T) {
	forEachSandboxStatus(t, func(t *testing.T, status k8sresources.SandboxStatus, ends bool) {
		run := newRun(runOne)
		run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
		started := metav1.NewTime(time.Now())
		run.Status.StartedAt = &started
		run.Status.PolicyName = testPolicy
		run.Status.Identity.ServiceAccountName = "sproozi-run1"
		sandbox := &k8sresources.FakeSandboxClient{Status: status}
		r, c := newReconcilerWithSandbox(sandbox, append(fixtures(), run)...)

		res := reconcileOnce(t, r, runOne)

		phase := getPhase(t, c, runOne)
		if ends {
			if !phase.IsTerminal() {
				t.Fatalf("phase = %q with sandbox %s, want a terminal phase", phase, status)
			}
			return
		}
		if phase != sprooziv1alpha1.AgentRunPhaseRunning {
			t.Fatalf("phase = %q with sandbox %s, want Running (wait)", phase, status)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("RequeueAfter = %s with sandbox %s, want a wake-up at the deadline", res.RequeueAfter, status)
		}
		if len(sandbox.Deleted) != 0 {
			t.Fatalf("sandbox %v deleted while it was %s", sandbox.Deleted, status)
		}
	})
}

// finishStoppedSession ends a stopped session's run only once its sandbox has
// finished or is gone.
func TestSandboxStatusTableFinishStoppedSession(t *testing.T) {
	forEachSandboxStatus(t, func(t *testing.T, status k8sresources.SandboxStatus, ends bool) {
		c := newStoppedManagedSession(t, false)
		sandbox := &k8sresources.FakeSandboxClient{Status: status, ExitCode: 137}
		r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: sandbox}

		res := reconcileOnce(t, r, runOne)

		phase := getPhase(t, c, runOne)
		if ends {
			if phase != sprooziv1alpha1.AgentRunPhaseSucceeded {
				t.Fatalf("phase = %q with sandbox %s, want Succeeded", phase, status)
			}
			return
		}
		if phase != sprooziv1alpha1.AgentRunPhaseRunning {
			t.Fatalf("phase = %q with sandbox %s, want Running (wait)", phase, status)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("RequeueAfter = %s with sandbox %s, want a poll", res.RequeueAfter, status)
		}
		if len(sandbox.Deleted) != 0 {
			t.Fatalf("sandbox %v released while it was %s", sandbox.Deleted, status)
		}
	})
}
