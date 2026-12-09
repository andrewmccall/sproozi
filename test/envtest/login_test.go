package envtest

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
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
