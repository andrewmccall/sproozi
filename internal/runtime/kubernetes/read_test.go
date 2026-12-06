package kubernetes_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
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

// Release revokes a run's contract, NetworkPolicy and ServiceAccount. A cache
// that has not yet seen one must not let release report it gone and leave it.
func TestRevokeConfirmsCachedAbsenceWithLiveRead(t *testing.T) {
	run := testRun("revoke-lag")
	name := kubernetes.RunName(run.UID)
	meta := metav1.ObjectMeta{Name: name, Namespace: kubernetes.AgentsNamespace}
	tests := []struct {
		object client.Object
		revoke func(context.Context, client.Client, client.Reader) error
	}{
		{&corev1.ConfigMap{ObjectMeta: meta}, func(ctx context.Context, c client.Client, live client.Reader) error {
			return kubernetes.RevokeAgentContract(ctx, c, live, run)
		}},
		{&networkingv1.NetworkPolicy{ObjectMeta: meta}, func(ctx context.Context, c client.Client, live client.Reader) error {
			return kubernetes.RevokeNetworkPolicy(ctx, c, live, name)
		}},
		{&corev1.ServiceAccount{ObjectMeta: meta}, func(ctx context.Context, c client.Client, live client.Reader) error {
			return kubernetes.RevokeServiceAccount(ctx, c, live, name)
		}},
	}
	for _, tt := range tests {
		t.Run(reflect.TypeOf(tt.object).Elem().Name(), func(t *testing.T) {
			live := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(tt.object).Build()
			if err := tt.revoke(context.Background(), laggingCache(live, tt.object), live); err != nil {
				t.Fatalf("revoke: %v", err)
			}
			err := live.Get(context.Background(), client.ObjectKeyFromObject(tt.object), tt.object.DeepCopyObject().(client.Object))
			if !apierrors.IsNotFound(err) {
				t.Fatalf("object the cache had not seen was left in place: get err = %v", err)
			}
		})
	}
}

// DeleteForRun reports NotFound as success; a lagging cache must not turn
// that into a skipped delete.
func TestDeleteForRunConfirmsCachedAbsenceWithLiveRead(t *testing.T) {
	run := testRun("delete-lag")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: kubernetes.RunName(run.UID), Namespace: kubernetes.AgentsNamespace,
		Labels: map[string]string{kubernetes.ManagedByLabel: kubernetes.ManagedByValue, kubernetes.RunUIDLabel: string(run.UID)}}}
	live := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	if err := kubernetes.NewPodSandboxClient(laggingCache(live, pod), live).DeleteForRun(context.Background(), pod.Name, string(run.UID)); err != nil {
		t.Fatalf("DeleteForRun: %v", err)
	}
	if err := live.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("sandbox the cache had not seen was not deleted: get err = %v", err)
	}
}

// A sandbox the cache has not yet seen is adopted, not re-created: re-creating
// it would need the resolver and fail on the Pod that already exists.
func TestEnsureSandboxAdoptsPodTheCacheHasNotSeen(t *testing.T) {
	run := testRunForSandbox("cccccccc-0000-0000-0000-000000000126")
	rt := testRuntime()
	existing := pinnedPod(t, kubernetes.BuildPodSpec(run, rt, run.Status.Identity.ServiceAccountName), rt)
	live := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testTrustConfigMap(t), existing).Build()
	outage := func(context.Context, string) (string, error) { return "", errors.New("resolver unavailable") }
	sandboxes := kubernetes.NewPodSandboxClient(laggingCache(live, existing), live).WithGatewayResolver(outage)
	if _, err := sandboxes.Ensure(context.Background(), run, rt); err != nil {
		t.Fatalf("Ensure re-created a sandbox the cache had not seen: %v", err)
	}
}

// A missing trust bundle makes the runtime invalid and fails the run, so the
// bundle is read live.
func TestValidateRuntimeReadsTrustBundleLive(t *testing.T) {
	bundle := testTrustConfigMap(t)
	live := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(bundle).Build()
	if err := kubernetes.NewPodSandboxClient(laggingCache(live, bundle), live).ValidateRuntime(context.Background(), testRuntime(), nil); err != nil {
		t.Fatalf("ValidateRuntime with a lagging cache: %v", err)
	}
	empty := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	err := kubernetes.NewPodSandboxClient(empty, empty).ValidateRuntime(context.Background(), testRuntime(), nil)
	if !errors.Is(err, kubernetes.ErrInvalidRuntime) {
		t.Fatalf("ValidateRuntime without a bundle = %v, want ErrInvalidRuntime", err)
	}
}
