package envtest

import (
	"context"
	"fmt"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// sandboxRemaining names the sandbox objects called name that still exist.
func sandboxRemaining(ctx context.Context, c client.Client, name string) error {
	key := client.ObjectKey{Namespace: k8sresources.AgentsNamespace, Name: name}
	for kind, obj := range map[string]client.Object{
		"Pod": &corev1.Pod{}, "ServiceAccount": &corev1.ServiceAccount{},
		"NetworkPolicy": &networkingv1.NetworkPolicy{}, "contract ConfigMap": &corev1.ConfigMap{},
	} {
		err := c.Get(ctx, key, obj)
		if err == nil {
			return fmt.Errorf("%s %s remains", kind, name)
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// A run deleted after its cleanup finalizer was removed: the run's delete
// event starts the release, with no finalizer to run it.
func TestAgentRunControllerReleasesSandboxOfRunDeletedWithoutFinalizer(t *testing.T) {
	c, ctx, ns := startAgentRunController(t)
	g := gomega.NewGomegaWithT(t)
	createControllerFixtures(t, c, ctx, ns)
	run := validAgentRun("finalizer-removed", ns)
	if err := c.Create(ctx, run); err != nil {
		t.Fatal(err)
	}
	var running sprooziv1alpha1.AgentRun
	g.Eventually(func() string {
		if err := c.Get(ctx, client.ObjectKeyFromObject(run), &running); err != nil {
			return ""
		}
		return running.Status.Identity.SandboxName
	}, controllerTimeout, pollInterval).ShouldNot(gomega.BeEmpty())
	name := running.Status.Identity.SandboxName
	g.Eventually(func() error { return sandboxRemaining(ctx, testClient, name) }, controllerTimeout, pollInterval).
		ShouldNot(gomega.Succeed(), "the run's sandbox objects were never created")

	g.Eventually(func() error {
		var latest sprooziv1alpha1.AgentRun
		if err := testClient.Get(ctx, client.ObjectKeyFromObject(run), &latest); err != nil {
			return err
		}
		latest.Finalizers = nil
		return testClient.Update(ctx, &latest)
	}, controllerTimeout, pollInterval).Should(gomega.Succeed())
	if err := testClient.Delete(ctx, run); err != nil {
		t.Fatal(err)
	}

	g.Eventually(func() error { return sandboxRemaining(ctx, testClient, name) }, controllerTimeout, pollInterval).
		Should(gomega.Succeed())
}

// Sandbox objects of a run deleted while the controller was down produce no
// event: the controller finds them when it starts.
func TestAgentRunControllerReleasesSandboxOfRunDeletedWhileDown(t *testing.T) {
	stopAgentRunController()
	ctx := t.Context()
	ensureNamespace(t, testClient, ctx, k8sresources.AgentsNamespace)
	uid := types.UID("6f1d2c3b-0000-4000-8000-00000000dead")
	name := k8sresources.RunName(uid)
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: k8sresources.AgentsNamespace, Labels: map[string]string{
			k8sresources.RunLabel:          "gone",
			k8sresources.RunNamespaceLabel: "default",
			k8sresources.RunUIDLabel:       string(uid),
			k8sresources.ManagedByLabel:    k8sresources.ManagedByValue,
		}}
	}
	partial := []client.Object{&corev1.ServiceAccount{ObjectMeta: meta()}, &networkingv1.NetworkPolicy{ObjectMeta: meta()}}
	for _, obj := range partial {
		if err := testClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	startAgentRunController(t)
	gomega.NewGomegaWithT(t).Eventually(func() error { return sandboxRemaining(ctx, testClient, name) },
		controllerTimeout, pollInterval).Should(gomega.Succeed())
}
