package controller_test

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/session"
)

// How long an expired managed run keeps its sandbox (ADR 0100). Every row uses
// a fresh reconciler, so the bounds hold across a controller restart: only the
// registration's deadline starts the clock.
func TestExpiredSessionKeepsItsSandboxOnlyWhileItCanBeSaved(t *testing.T) {
	t.Parallel()
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	ended := func(id string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ContainerID: id, FinishedAt: metav1.Now()}}
	}
	madeUp := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "ContainerStatusUnknown"}}
	type row struct {
		passed          time.Duration
		phase           registry.Phase
		agent, helper   corev1.ContainerState
		task, cancel    bool
		noPod, otherPod bool
		want            sprooziv1alpha1.AgentRunPhase
	}
	const held, timedOut = sprooziv1alpha1.AgentRunPhaseRunning, sprooziv1alpha1.AgentRunPhaseTimedOut
	saving := row{passed: time.Minute, phase: registry.Active, agent: ended("a"), helper: running, want: held}
	with := func(edit func(*row)) row { r := saving; edit(&r); return r }
	for name, tc := range map[string]row{
		"agent ended, not saved yet":      saving,
		"stop in progress":                with(func(r *row) { r.phase = registry.Stopping }),
		"agent still stopping":            with(func(r *row) { r.agent, r.passed = running, 5*time.Second }),
		"agent not stopped in time":       with(func(r *row) { r.agent, r.want = running, timedOut }),
		"agent end made up by a kubelet":  with(func(r *row) { r.agent, r.want = madeUp, timedOut }),
		"just inside the bound":           with(func(r *row) { r.passed = session.SaveGrace - 20*time.Second }),
		"past the bound":                  with(func(r *row) { r.passed, r.want = session.SaveGrace+time.Second, timedOut }),
		"stop in progress past the bound": with(func(r *row) { r.phase, r.passed, r.want = registry.Stopping, session.SaveGrace+time.Second, timedOut }),
		"helper ended":                    with(func(r *row) { r.helper, r.want = ended("h"), timedOut }),
		"never active":                    with(func(r *row) { r.phase, r.want = registry.Prepared, timedOut }),
		"task":                            with(func(r *row) { r.task, r.want = true, timedOut }),
		"no Pod":                          with(func(r *row) { r.noPod, r.want = true, timedOut }),
		"another Pod":                     with(func(r *row) { r.otherPod, r.want = true, timedOut }),
		"cancelled":                       with(func(r *row) { r.cancel, r.want = true, sprooziv1alpha1.AgentRunPhaseCancelled }),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, c, _ := managedShapeCluster(t, nil)
			ctx := context.Background()
			run := getRun(t, c, managedRunName)
			podName := k8sresources.RunName(run.UID)
			if !tc.noPod {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: k8sresources.AgentsNamespace, UID: "pod-uid",
					Labels: map[string]string{k8sresources.ManagedByLabel: k8sresources.ManagedByValue, k8sresources.RunUIDLabel: string(run.UID)}},
					Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
						{Name: "agent", ContainerID: "a", State: tc.agent},
						{Name: k8sresources.CaptureContainer, ContainerID: "h", State: tc.helper}}}}
				if tc.otherPod {
					pod.UID = types.UID("another-uid")
				}
				if err := c.Create(ctx, pod); err != nil {
					t.Fatal(err)
				}
			}
			editRegistration(t, c, registry.NameForRun(managedRunName), func(doc map[string]any) {
				doc["phase"], doc["podUid"] = string(tc.phase), "pod-uid"
				reg := doc["registration"].(map[string]any)
				reg["originalDeadline"] = time.Now().Add(-tc.passed).UTC().Format(time.RFC3339Nano)
				if tc.task {
					reg["task"] = "work"
				}
			})
			run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
			run.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			run.Status.Identity.SandboxName = podName
			if err := c.Status().Update(ctx, &run); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				run.Spec.Cancel = true
				if err := c.Update(ctx, &run); err != nil {
					t.Fatal(err)
				}
			}
			result, err := reconcileNamed(r, managedRunName)
			if err != nil {
				t.Fatal(err)
			}
			if phase := getPhase(t, c, managedRunName); phase != tc.want {
				ready := getRun(t, c, managedRunName).Status.Conditions
				t.Fatalf("phase = %s, want %s (%+v)", phase, tc.want, ready)
			}
			if tc.want == held && (result.RequeueAfter <= 0 || result.RequeueAfter > session.SaveGrace-tc.passed) {
				t.Fatalf("wakes after %s, not within the bound", result.RequeueAfter)
			}
		})
	}
}
