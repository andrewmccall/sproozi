package envtest

import (
	"context"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// The API server accepts a login claim named for the longest namespace, and
// the sandbox Pod that mounts it: nothing it derives from the claim's name
// must be a DNS label, which would refuse the dot (ADR 0084).
func TestSandboxEnsureCreatesALoginClaimForTheLongestNamespace(t *testing.T) {
	c, ctx, ns := startAgentRunController(t)
	createControllerFixtures(t, c, ctx, ns)

	rt := validAgentRuntime(ns)
	rt.Namespace = strings.Repeat("n", validation.DNS1123LabelMaxLength)
	rt.Spec.ClientConfig.Harness = "claude-code"
	rt.Spec.ClientConfig.SignIn = &sprooziv1alpha1.RuntimeSignIn{Claims: &sprooziv1alpha1.RuntimeLoginClaims{}}
	run := &sprooziv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "login", Namespace: rt.Namespace, UID: types.UID("longest-namespace-login-uid")},
		Status:     sprooziv1alpha1.AgentRunStatus{Identity: sprooziv1alpha1.AgentRunIdentity{ServiceAccountName: "login"}},
	}
	sandboxes := k8sresources.NewPodSandboxClient(testClient, testClient).WithGatewayResolver(testGatewayResolver)
	name, err := sandboxes.Ensure(ctx, run, rt)
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() { _ = sandboxes.DeleteForRun(t.Context(), name, string(run.UID)) })
	claim := client.ObjectKey{Namespace: k8sresources.AgentsNamespace, Name: k8sresources.LoginClaim(rt, "")}
	var stored corev1.PersistentVolumeClaim
	if err := testClient.Get(ctx, claim, &stored); err != nil {
		t.Fatalf("login claim %s: %v", claim, err)
	}
	if stored.Labels[k8sresources.LoginNamespaceLabel] != rt.Namespace {
		t.Fatalf("login claim labels %v", stored.Labels)
	}
}

// secretName takes a dotted Secret name within the API server's own limits.
func TestAgentRuntimeSignInSecretNameAcceptsANamespacePrefix(t *testing.T) {
	ns := newNamespace(t)
	for i, tc := range []struct {
		secret  string
		allowed bool
	}{
		{ns + ".claude-sign-in", true},
		{ns + "." + strings.Repeat("s", validation.DNS1123SubdomainMaxLength-len(ns)-1), true},
		{ns + "." + strings.Repeat("s", validation.DNS1123SubdomainMaxLength-len(ns)), false},
		{ns + "..claude-sign-in", false},
		{ns + ".Claude", false},
		{"." + ns, false},
		{ns + ".", false},
	} {
		rt := validAgentRuntime(ns)
		rt.Name = rt.Name + "-" + string(rune('a'+i))
		rt.Spec.ClientConfig.SignIn = &sprooziv1alpha1.RuntimeSignIn{SecretName: tc.secret, Key: "token"}
		if err := testClient.Create(t.Context(), rt); (err == nil) != tc.allowed {
			t.Errorf("secretName %q: allowed=%v, error=%v", tc.secret, tc.allowed, err)
		}
	}
}

// A login's later runs use its claim although admission would refuse a new
// one. Admission answers a create before the API server sees that the claim
// exists, so a used-up quota, or a LimitRange added since, once kept every
// later run of the login from its Pod.
func TestAgentRunControllerUsesAnExistingLoginClaimThatCouldNotBeCreatedNow(t *testing.T) {
	newClaim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: k8sresources.AgentsNamespace, Name: "another-login"},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("16Mi")}}},
	}
	for name, tc := range map[string]struct {
		limit   func(t *testing.T)
		refused string // what admission answers the create of a new claim with
	}{
		"limitrange": {
			limit: func(t *testing.T) {
				createLimitRange(t, k8sresources.AgentsNamespace, corev1.LimitRangeItem{Type: corev1.LimitTypePersistentVolumeClaim,
					Min: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}})
			},
			refused: "minimum storage usage per PersistentVolumeClaim is 1Gi",
		},
		"quota": {
			limit: func(t *testing.T) {
				one := corev1.ResourceList{corev1.ResourcePersistentVolumeClaims: resource.MustParse("1")}
				quota := &corev1.ResourceQuota{
					ObjectMeta: metav1.ObjectMeta{Namespace: k8sresources.AgentsNamespace, Name: "claims"},
					Spec:       corev1.ResourceQuotaSpec{Hard: one}}
				if err := testClient.Create(t.Context(), quota); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = testClient.Delete(context.Background(), quota) })
				// The quota controller, which envtest does not run, counts.
				quota.Status = corev1.ResourceQuotaStatus{Hard: one, Used: one}
				if err := testClient.Status().Update(t.Context(), quota); err != nil {
					t.Fatal(err)
				}
			},
			refused: "exceeded quota: claims",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, ctx, ns := startAgentRunController(t)
			g := gomega.NewGomegaWithT(t)
			createControllerFixtures(t, c, ctx, ns)
			createRuntimeAndTemplate(t, c, ctx, ns, "login", func(rt *sprooziv1alpha1.AgentRuntime) {
				rt.Spec.ClientConfig.Harness = "claude-code"
				rt.Spec.ClientConfig.SignIn = &sprooziv1alpha1.RuntimeSignIn{Claims: &sprooziv1alpha1.RuntimeLoginClaims{}}
			})
			startsItsPod := func(name string) {
				t.Helper()
				run := validAgentRun(name, ns)
				run.Spec.TemplateRef.Name = "login"
				createRun(t, c, ctx, run)
				g.Eventually(func() string {
					live, ready := readyCondition(t, ctx, run)
					if live.Status.Identity.SandboxName == "" {
						return ready.Reason + ": " + ready.Message
					}
					return ""
				}, controllerTimeout, pollInterval).Should(gomega.BeEmpty(), "%s run should get its Pod", name)
			}

			startsItsPod("first")
			// Cleanup runs last to first: the limit is gone, and seen to be,
			// before the next test needs a claim.
			newClaimAnswer := func() string {
				if err := testClient.Create(context.Background(), newClaim.DeepCopy(), client.DryRunAll); err != nil {
					return err.Error()
				}
				return ""
			}
			t.Cleanup(func() {
				gomega.NewGomegaWithT(t).Eventually(newClaimAnswer, controllerTimeout, pollInterval).Should(gomega.BeEmpty())
			})
			tc.limit(t)
			g.Eventually(newClaimAnswer, controllerTimeout, pollInterval).Should(gomega.ContainSubstring(tc.refused))
			startsItsPod("second")
		})
	}
}
