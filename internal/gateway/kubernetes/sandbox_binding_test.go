package kubernetes_test

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	internalgateway "github.com/andrewmccall/sproozi/internal/gateway"
	gateway "github.com/andrewmccall/sproozi/internal/gateway/kubernetes"
)

const replacementSandboxUID = "sandbox-pod-uid-replacement"

func sandboxPod(t *testing.T, c client.Client) *corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testAgentsNamespace, Name: cacheTestSandboxName}, &pod); err != nil {
		t.Fatal(err)
	}
	return &pod
}

func deleteSandboxPod(t *testing.T, c client.Client) {
	t.Helper()
	if err := c.Delete(context.Background(), sandboxPod(t, c)); err != nil {
		t.Fatal(err)
	}
}

// replaceSandboxPod recreates the sandbox Pod under the same name, as the API
// server does for a new Pod: it has a new UID.
func replaceSandboxPod(t *testing.T, c client.Client) {
	t.Helper()
	deleteSandboxPod(t, c)
	pod := &corev1.Pod{}
	pod.Name, pod.Namespace, pod.UID = cacheTestSandboxName, testAgentsNamespace, types.UID(replacementSandboxUID)
	pod.Status.Phase = corev1.PodRunning
	if err := c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
}

func endSandboxPod(phase corev1.PodPhase) func(*testing.T, client.Client) {
	return func(t *testing.T, c client.Client) {
		t.Helper()
		pod := sandboxPod(t, c)
		pod.Status.Phase = phase
		if err := c.Status().Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
}

// An open session keeps the run's authority only while the Pod its token was
// issued to is still the run's sandbox. The AgentRun and its ServiceAccount
// are unchanged here, so only the Pod binding can revoke the session; it does
// so by the next live recheck.
func TestRevalidationRequiresTheSessionsSandboxPod(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, client.Client)
		want   error
	}{
		{"running Pod", func(*testing.T, client.Client) {}, nil},
		{"deleted Pod", deleteSandboxPod, internalgateway.ErrGrantRevoked},
		{"replaced Pod", replaceSandboxPod, internalgateway.ErrGrantRevoked},
		{"succeeded Pod", endSandboxPod(corev1.PodSucceeded), internalgateway.ErrGrantRevoked},
		{"failed Pod", endSandboxPod(corev1.PodFailed), internalgateway.ErrGrantRevoked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCacheFixture(t)
			grant, err := f.authenticator.Authenticate(context.Background(), "token")
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, f.live)
			tc.change(t, f.cached)
			*f.now = f.now.Add(gateway.LiveRecheckInterval)
			err = f.authenticator.Revalidate(context.Background(), grant)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Revalidate() after the live recheck = %v, want %v", err, tc.want)
			}
		})
	}
}

// A session from the replacement Pod, whose live rechecks keep succeeding, must
// not stand in for the replaced Pod's session: each Pod's sessions are checked
// live on their own schedule.
func TestReplacementPodSessionDoesNotKeepTheReplacedPodsSessionOpen(t *testing.T) {
	f := newCacheFixture(t)
	f.authenticator = gateway.NewAuthenticator(
		tokenReviewerForPods(map[string]string{"old": cacheTestSandboxUID, "new": replacementSandboxUID}),
		"sproozi-gateway", f.live, testAgentsNamespace).WithWatchCache(f.cached)
	f.authenticator.SetClock(func() time.Time { return *f.now })
	old, err := f.authenticator.Authenticate(context.Background(), "old")
	if err != nil {
		t.Fatal(err)
	}
	replaceSandboxPod(t, f.live)
	replaceSandboxPod(t, f.cached)
	*f.now = f.now.Add(time.Millisecond)
	if _, err := f.authenticator.Authenticate(context.Background(), "old"); !errors.Is(err, gateway.ErrSandboxPodMismatch) {
		t.Fatalf("new connection from the replaced Pod = %v, want ErrSandboxPodMismatch", err)
	}
	current, err := f.authenticator.Authenticate(context.Background(), "new")
	if err != nil {
		t.Fatal(err)
	}
	revoked := false
	for range 2 * int(gateway.LiveRecheckInterval/time.Second) {
		*f.now = f.now.Add(time.Second)
		// The replacement's session revalidates first on every tick.
		if err := f.authenticator.Revalidate(context.Background(), current); err != nil {
			t.Fatalf("replacement Pod's session = %v, want kept", err)
		}
		if err := f.authenticator.Revalidate(context.Background(), old); err != nil {
			if !errors.Is(err, internalgateway.ErrGrantRevoked) {
				t.Fatalf("replaced Pod's session = %v, want revoked", err)
			}
			revoked = true
			break
		}
	}
	if !revoked {
		t.Fatal("the replaced Pod's session outlived two live recheck intervals")
	}
}

// A sandbox Pod read that gives no answer revokes rather than assume the Pod is
// still the sandbox, as first authentication refuses in the same case.
func TestRevalidationFailsClosedWhenTheSandboxPodCannotBeRead(t *testing.T) {
	f := newCacheFixture(t)
	var unavailable bool
	f.live = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(cacheFixtureObjects()...).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok && unavailable {
				return apierrors.NewServiceUnavailable("the API server is unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	f.authenticator = gateway.NewAuthenticator(tokenReviewer(), "sproozi-gateway", f.live, testAgentsNamespace).
		WithWatchCache(f.cached)
	f.authenticator.SetClock(func() time.Time { return *f.now })
	grant, err := f.authenticator.Authenticate(context.Background(), "token")
	if err != nil {
		t.Fatal(err)
	}
	unavailable = true
	*f.now = f.now.Add(gateway.LiveRecheckInterval)
	err = f.authenticator.Revalidate(context.Background(), grant)
	if !errors.Is(err, internalgateway.ErrGrantRevoked) || !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("Revalidate() with the Pod unreadable = %v, want revoked with the read failure", err)
	}
}

// A grant that names no sandbox Pod cannot be revalidated: every grant
// Authenticate issues names the Pod its token was bound to.
func TestRevalidationRefusesAGrantWithoutItsSandboxPod(t *testing.T) {
	f := newCacheFixture(t)
	grant, err := f.authenticator.Authenticate(context.Background(), "token")
	if err != nil {
		t.Fatal(err)
	}
	unbound := grant.Clone()
	unbound.Sandbox = internalgateway.Reference{}
	if err := f.authenticator.Revalidate(context.Background(), unbound); !errors.Is(err, internalgateway.ErrGrantRevoked) {
		t.Fatalf("Revalidate() of a grant without its Pod = %v, want revoked", err)
	}
}
