package controller_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/controller"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// laggingCache is a cached client that has not yet observed hidden: its Get
// reports them NotFound while live holds them. Writes reach live.
func laggingCache(live client.WithWatch, hidden ...client.Object) client.Client {
	return interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			for _, h := range hidden {
				if key == client.ObjectKeyFromObject(h) && reflect.TypeOf(obj) == reflect.TypeOf(h) {
					return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// newLaggingReconciler returns a reconciler whose cache has not yet observed
// hidden, and the live client that holds every object.
func newLaggingReconciler(objs []client.Object, hidden ...client.Object) (*controller.AgentRunReconciler, client.WithWatch) {
	live := fake.NewClientBuilder().
		WithScheme(newScheme()).
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}, &corev1.Pod{}).
		Build()
	cache := laggingCache(live, hidden...)
	return &controller.AgentRunReconciler{
		Client:        cache,
		APIReader:     live,
		SandboxClient: k8sresources.NewPodSandboxClient(cache, live),
	}, live
}

// A missing template, policy or runtime fails the run for good, so a cache
// that has not yet seen one must not decide it.
func TestReconcilerConfirmsCachedMissingReferenceBeforeFailing(t *testing.T) {
	t.Parallel()

	for i, kind := range []string{"AgentRuntime", "AgentPolicy", "AgentTemplate"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			objs := fixtures()
			run := newRun(runOne)
			run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
			r, live := newLaggingReconciler(append(objs, run), objs[i])
			r.SandboxClient = &k8sresources.FakeSandboxClient{}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if phase := getPhase(t, live, runOne); phase != sprooziv1alpha1.AgentRunPhaseAdmitted {
				t.Fatalf("phase = %q, want Admitted: the %s exists", phase, kind)
			}
		})
	}
}

// A run admitted before status.policyName existed counts against its
// template's policy; a cache that has not yet seen the template must not
// drop it from that policy's cap.
func TestReconcilerCountsLegacyActiveRunTheCacheHasNotResolved(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxActiveRuns = ptr.To(int32(1))
	legacy := fixtures()[2].(*sprooziv1alpha1.AgentTemplate)
	legacy.Name = "sre-legacy"
	active := newRun(runOne)
	active.Spec.TemplateRef.Name = legacy.Name
	active.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	queued := newRun("run2")
	queued.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	r, live := newLaggingReconciler(append(objs, legacy, active, queued), legacy)
	r.SandboxClient = &k8sresources.FakeSandboxClient{}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "run2", Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	assertReadyMessage(t, live, "run2", "WaitingForConcurrencyCap", "policy cap 1 (AgentPolicy sre) reached")
}

// An earlier queued run whose template or policy the cache has not yet seen
// keeps its place: a later run must not take the slot ahead of it.
func TestReconcilerQueueKeepsEarlierRunTheCacheHasNotResolved(t *testing.T) {
	t.Parallel()

	for i, kind := range []string{"AgentPolicy", "AgentTemplate"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			early := secondPolicy("early", nil)
			earlier := newRun("a-earlier")
			earlier.Spec.TemplateRef.Name = "early"
			earlier.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
			earlier.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
			later := newRun("b-later")
			later.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
			later.CreationTimestamp = metav1.NewTime(time.Now())
			r, live := newLaggingReconciler(append(append(fixtures(), early...), earlier, later), early[i])
			r.SandboxClient = &k8sresources.FakeSandboxClient{}
			r.MaxActiveRuns = 1

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: later.Name, Namespace: testNS}}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if phase := getPhase(t, live, later.Name); phase != sprooziv1alpha1.AgentRunPhaseQueued {
				t.Fatalf("%s phase = %q, want Queued behind %s", later.Name, phase, earlier.Name)
			}
			assertReadyMessage(t, live, later.Name, "WaitingForConcurrencyCap", "cluster cap 1")
		})
	}
}

// Release recovers a sandbox whose name was never recorded. A cache that has
// not yet seen the Pod must not let release revoke the run's containment while
// the Pod runs.
func TestReleaseRecoversSandboxTheCacheHasNotSeen(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	run := newRun("release-lag")
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseCancelled
	name := k8sresources.RunName(run.UID)
	labels := map[string]string{k8sresources.ManagedByLabel: k8sresources.ManagedByValue, k8sresources.RunUIDLabel: string(run.UID)}
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k8sresources.AgentsNamespace, Labels: labels}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k8sresources.AgentsNamespace, Labels: labels,
		Finalizers: []string{k8sresources.ManagedWriterFenceFinalizer}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	r, live := newLaggingReconciler([]client.Object{run, np, pod}, pod)

	complete, err := r.ReconcileRelease(ctx, run)
	if err != nil || complete {
		t.Fatalf("release = (%v, %v), want incomplete while the sandbox runs", complete, err)
	}
	if err := live.Get(ctx, client.ObjectKeyFromObject(np), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("containment revoked while the sandbox runs: %v", err)
	}
	var stopping corev1.Pod
	if err := live.Get(ctx, client.ObjectKeyFromObject(pod), &stopping); err != nil || stopping.DeletionTimestamp.IsZero() {
		t.Fatalf("sandbox not deleted: deletionTimestamp %v, err %v", stopping.DeletionTimestamp, err)
	}
}
