package controller_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/controller"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// holdFinalizer stands in for the kubelet: a Pod that carries it stays,
// deleting, until the test removes it.
const holdFinalizer = "test.sproozi.com/hold"

// runLabels are the identity labels the controller writes on every sandbox
// object of run.
func runLabels(run *sprooziv1alpha1.AgentRun) map[string]string {
	return map[string]string{
		k8sresources.RunLabel:          run.Name,
		k8sresources.RunNamespaceLabel: run.Namespace,
		k8sresources.RunUIDLabel:       string(run.UID),
		k8sresources.ManagedByLabel:    k8sresources.ManagedByValue,
	}
}

// sandboxObjects returns the four kinds of sandbox object of run, as the
// controller creates them, with the Pod in phase and holding finalizers.
func sandboxObjects(run *sprooziv1alpha1.AgentRun, phase corev1.PodPhase, finalizers ...string) []client.Object {
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: k8sresources.RunName(run.UID), Namespace: k8sresources.AgentsNamespace, Labels: runLabels(run)}
	}
	pod := &corev1.Pod{ObjectMeta: meta(), Status: corev1.PodStatus{Phase: phase}}
	pod.UID = "pod-" + run.UID
	pod.Finalizers = finalizers
	return []client.Object{
		&corev1.ServiceAccount{ObjectMeta: meta()},
		&networkingv1.NetworkPolicy{ObjectMeta: meta()},
		&corev1.ConfigMap{ObjectMeta: meta()},
		pod,
	}
}

func sandboxRequest(uid types.UID) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: k8sresources.AgentsNamespace, Name: k8sresources.RunName(uid)}}
}

// present names the kinds of sandbox object of uid that still exist; a Pod
// that is deleting counts as present.
func present(t *testing.T, c client.Client, uid types.UID) []string {
	t.Helper()
	key := sandboxRequest(uid).NamespacedName
	var out []string
	for kind, obj := range map[string]client.Object{
		"ServiceAccount": &corev1.ServiceAccount{}, "NetworkPolicy": &networkingv1.NetworkPolicy{},
		"ConfigMap": &corev1.ConfigMap{}, "Pod": &corev1.Pod{},
	} {
		err := c.Get(context.Background(), key, obj)
		if err == nil {
			out = append(out, kind)
		} else if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	return out
}

func releaseDeletedRun(t *testing.T, r *controller.AgentRunReconciler, uid types.UID) error {
	t.Helper()
	_, err := r.ReleaseDeletedRun(context.Background(), sandboxRequest(uid))
	return err
}

func deletedRunReconciler(objs ...client.Object) (*controller.AgentRunReconciler, client.Client) {
	c := newClientBuilder().WithObjects(objs...).WithStatusSubresource(&sprooziv1alpha1.AgentRun{}, &corev1.Pod{}).Build()
	return &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: k8sresources.NewPodSandboxClient(c, c)}, c
}

// The reviewer's repro: someone removes the cleanup finalizer and deletes the
// run. The run's sandbox objects are released in the order the finalizer
// would have: the Pod first, and its NetworkPolicy only once it is gone.
func TestDeletedRunReleaseAfterFinalizerRemovalReleasesEverySandboxObject(t *testing.T) {
	ctx := context.Background()
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}, append(fixtures(), newRun(runOne))...)
	driveToRunning(t, r, runOne)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}); err != nil {
		t.Fatal(err)
	}
	run := getRun(t, c, runOne)
	// The Pod the sandbox client created; the fake client does not create one.
	pod := sandboxObjects(&run, corev1.PodRunning, holdFinalizer)[3]
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	r.SandboxClient = k8sresources.NewPodSandboxClient(c, c)
	if got := present(t, c, run.UID); len(got) != 4 {
		t.Fatalf("before: present %v, want all four kinds", got)
	}

	run.Finalizers = nil
	if err := c.Update(ctx, &run); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &run); err != nil {
		t.Fatal(err)
	}

	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	var deleting corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), &deleting); err != nil || deleting.DeletionTimestamp.IsZero() {
		t.Fatalf("sandbox Pod not deleted: %v %+v", err, deleting.ObjectMeta)
	}
	if got := present(t, c, run.UID); len(got) != 4 {
		t.Fatalf("released %v before the Pod was gone; want everything kept while it runs", got)
	}

	deleting.Finalizers = nil // the kubelet ends the Pod
	if err := c.Update(ctx, &deleting); err != nil {
		t.Fatal(err)
	}
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, run.UID); len(got) != 0 {
		t.Fatalf("after the Pod is gone, still present: %v", got)
	}
}

// A run deleted while the controller was down leaves its objects behind with
// no event: the ServiceAccount informer's first list finds them.
func TestDeletedRunReleaseOfRunDeletedWhileControllerWasDown(t *testing.T) {
	run := newRun("gone")
	r, c := deletedRunReconciler(sandboxObjects(run, corev1.PodSucceeded)...)
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, run.UID); len(got) != 0 {
		t.Fatalf("still present: %v", got)
	}
}

// Provisioning interrupted before the Pod: a ServiceAccount and a
// NetworkPolicy, and no Pod or contract.
func TestDeletedRunReleaseOfPartialSandbox(t *testing.T) {
	run := newRun("partial")
	objs := sandboxObjects(run, corev1.PodRunning)
	r, c := deletedRunReconciler(objs[0], objs[1])
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, run.UID); len(got) != 0 {
		t.Fatalf("still present: %v", got)
	}
}

// A run deleted and created again under the same name has a new UID: the old
// run's objects are released and the new run's are left alone.
func TestDeletedRunReleaseOfReplacedRunLeavesTheNewRun(t *testing.T) {
	old := newRun(runOne)
	replacement := newRun(runOne)
	replacement.UID = "test-uid-run1-again"
	objs := append(sandboxObjects(old, corev1.PodRunning), sandboxObjects(replacement, corev1.PodRunning)...)
	r, c := deletedRunReconciler(append(objs, replacement)...)
	if err := releaseDeletedRun(t, r, old.UID); err != nil {
		t.Fatal(err)
	}
	if err := releaseDeletedRun(t, r, replacement.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, old.UID); len(got) != 0 {
		t.Fatalf("replaced run's objects still present: %v", got)
	}
	if got := present(t, c, replacement.UID); len(got) != 4 {
		t.Fatalf("new run's objects: present %v, want all four kinds", got)
	}
}

// Only a live read proves a run gone. A failed read, or a cache that has
// not yet seen the run, releases nothing.
func TestDeletedRunReleaseNeedsALiveNotFound(t *testing.T) {
	t.Run("live read fails", func(t *testing.T) {
		run := newRun("unreadable")
		live := newClientBuilder().WithObjects(sandboxObjects(run, corev1.PodRunning)...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*sprooziv1alpha1.AgentRun); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: "sproozi.com", Resource: "agentruns"}, key.Name, errors.New("denied"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &controller.AgentRunReconciler{Client: live, APIReader: live, SandboxClient: k8sresources.NewPodSandboxClient(live, live)}
		if err := releaseDeletedRun(t, r, run.UID); err == nil {
			t.Fatal("ReleaseDeletedRun() succeeded; want the read error so it retries")
		}
		if got := present(t, live, run.UID); len(got) != 4 {
			t.Fatalf("released on a failed read: present %v", got)
		}
	})
	t.Run("cache has not seen the run", func(t *testing.T) {
		run := newRun("lagging")
		r, live := newLaggingReconciler(append(sandboxObjects(run, corev1.PodRunning), run), run)
		if err := releaseDeletedRun(t, r, run.UID); err != nil {
			t.Fatal(err)
		}
		if got := present(t, live, run.UID); len(got) != 4 {
			t.Fatalf("released on a cached NotFound: present %v", got)
		}
	})
}

// A run that exists, deleting or not, is its own reconcile's to release.
func TestDeletedRunReleaseLeavesARunThatExists(t *testing.T) {
	run := newRun("alive")
	r, c := deletedRunReconciler(append(sandboxObjects(run, corev1.PodRunning), run)...)
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, run.UID); len(got) != 4 {
		t.Fatalf("present %v, want all four kinds", got)
	}
}

// An object without the controller's identity labels, or managed by someone
// else, is never touched, even when it has a sandbox name.
func TestDeletedRunReleaseLeavesObjectsTheControllerDidNotLabel(t *testing.T) {
	for name, labels := range map[string]func(*sprooziv1alpha1.AgentRun) map[string]string{
		"unlabelled": func(*sprooziv1alpha1.AgentRun) map[string]string { return nil },
		"other manager": func(run *sprooziv1alpha1.AgentRun) map[string]string {
			l := runLabels(run)
			l[k8sresources.ManagedByLabel] = "someone-else"
			return l
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := newRun("foreign")
			objs := sandboxObjects(run, corev1.PodSucceeded)
			for _, obj := range objs {
				obj.SetLabels(labels(run))
			}
			r, c := deletedRunReconciler(objs...)
			if err := releaseDeletedRun(t, r, run.UID); err != nil {
				t.Fatal(err)
			}
			if got := present(t, c, run.UID); len(got) != 4 {
				t.Fatalf("present %v, want all four kinds untouched", got)
			}
		})
	}
}

// A managed session's Pod carries the executor's writer fence. The
// deleted-run release deletes the Pod and leaves the fence for the executor to release.
func TestDeletedRunReleaseLeavesTheWriterFence(t *testing.T) {
	ctx := context.Background()
	run := newRun("managed")
	objs := sandboxObjects(run, corev1.PodRunning, k8sresources.ManagedWriterFenceFinalizer)
	r, c := deletedRunReconciler(objs...)
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(objs[3]), &pod); err != nil {
		t.Fatal(err)
	}
	if pod.DeletionTimestamp.IsZero() || len(pod.Finalizers) != 1 || pod.Finalizers[0] != k8sresources.ManagedWriterFenceFinalizer {
		t.Fatalf("Pod not deleting with its writer fence: %+v", pod.ObjectMeta)
	}
	if got := present(t, c, run.UID); len(got) != 4 {
		t.Fatalf("released %v while the Pod runs", got)
	}

	pod.Status.Phase = corev1.PodSucceeded // its containers stopped
	if err := c.Status().Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	if err := releaseDeletedRun(t, r, run.UID); err != nil {
		t.Fatal(err)
	}
	if got := present(t, c, run.UID); len(got) != 1 || got[0] != "Pod" {
		t.Fatalf("present %v, want only the fenced Pod", got)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(objs[3]), &pod); err != nil || len(pod.Finalizers) != 1 {
		t.Fatalf("writer fence stripped: %v %+v", err, pod.ObjectMeta)
	}
}
