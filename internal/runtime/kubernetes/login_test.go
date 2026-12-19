package kubernetes_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

const (
	teamA = "team-a"
	teamB = "team-b"
	// oldLoginClaim is the claim name of the default Claude Code login before
	// logins were separated by namespace (ADR 0084).
	oldLoginClaim = "sproozi-login-claude-code-default"
	// oldLoginClaims selects the claims left from before ADR 0084: the
	// cleanup command in the AgentRuntime reference uses it.
	oldLoginClaims = "sproozi.com/login=true,!sproozi.com/login-namespace"
)

// signInClaim is the claim a Pod mounts as its sign-in, or "" for none.
func signInClaim(pod *corev1.Pod) string {
	for _, v := range pod.Spec.Volumes {
		if v.Name == signInVolume && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

// claimRuntime is a Claude Code runtime in namespace whose logins are kept
// in claims.
func claimRuntime(namespace, name string) *api.AgentRuntime {
	rt := testRuntime()
	rt.Namespace, rt.Name = namespace, name
	rt.Spec.ClientConfig.Harness = testClaudeHarness
	rt.Spec.ClientConfig.SignIn = &api.RuntimeSignIn{Claims: &api.RuntimeLoginClaims{}}
	return rt
}

// Runtimes of one harness in two namespaces keep their logins in two claims,
// so a run in one namespace cannot read or overwrite the other's sign-in;
// two runtimes in one namespace still share the login (ADR 0084).
func TestRunsInDifferentNamespacesUseDifferentLoginClaims(t *testing.T) {
	claimFor := func(namespace, runtime string) string {
		rt := claimRuntime(namespace, runtime)
		run := testRunForSandbox("cccccccc-0000-0000-0000-000000000401")
		run.Namespace = namespace
		claim := signInClaim(kubernetes.BuildPodSpec(run, rt, "sa"))
		if claim == "" {
			t.Fatalf("%s/%s: no sign-in claim", namespace, runtime)
		}
		return claim
	}
	a, b := claimFor(teamA, "claude-alice"), claimFor(teamB, "claude-bob")
	if a == b {
		t.Fatalf("team-a and team-b runs share login claim %q", a)
	}
	if again := claimFor(teamA, "claude-carol"); again != a {
		t.Fatalf("two runtimes in %s use claims %q and %q, want one shared login", teamA, a, again)
	}
	if want := "team-a.sproozi-login-claude-code-default"; a != want {
		t.Fatalf("claim = %q, want %q", a, want)
	}
}

// A managed session mounts its own named login, in its runtime's namespace.
func TestManagedSessionsInDifferentNamespacesUseDifferentLoginClaims(t *testing.T) {
	claimFor := func(namespace, login string) string {
		run, runtime, binding := managedFixture()
		run.Namespace, runtime.Namespace = namespace, namespace
		runtime.Spec.ClientConfig.SignIn = &api.RuntimeSignIn{Claims: &api.RuntimeLoginClaims{}}
		binding.Login = login
		pod, err := kubernetes.BuildManagedPodSpec(run, runtime, binding)
		if err != nil {
			t.Fatal(err)
		}
		return signInClaim(pod)
	}
	if a, b := claimFor(teamA, "work"), claimFor(teamB, "work"); a == b || a != "team-a.sproozi-login-codex-work" {
		t.Fatalf("team-a claim %q, team-b claim %q", a, b)
	}
	if a, again := claimFor(teamA, ""), claimFor(teamA, harness.DefaultLogin); a != again {
		t.Fatalf("one login in one namespace uses claims %q and %q", a, again)
	}
}

// The longest namespace, harness and login still make a valid claim name,
// which the API server checks as a DNS subdomain.
func TestLoginClaimAtTheLengthLimitIsAValidName(t *testing.T) {
	namespace := strings.Repeat("n", validation.DNS1123LabelMaxLength)
	login := strings.Repeat("l", harness.LoginMaxLength)
	run, runtime, binding := managedFixture()
	run.Namespace, runtime.Namespace = namespace, namespace
	runtime.Spec.ClientConfig.Harness = string(harness.NativeCopilot)
	runtime.Spec.ClientConfig.SignIn = &api.RuntimeSignIn{Claims: &api.RuntimeLoginClaims{}}
	binding.Harness, binding.Login = harness.NativeCopilot, login
	pod, err := kubernetes.BuildManagedPodSpec(run, runtime, binding)
	if err != nil {
		t.Fatal(err)
	}
	claim := signInClaim(pod)
	if want := namespace + ".sproozi-login-copilot-" + login; claim != want {
		t.Fatalf("claim = %q, want %q", claim, want)
	}
	if problems := validation.IsDNS1123Subdomain(claim); len(problems) != 0 {
		t.Fatalf("claim %q is not a valid name: %v", claim, problems)
	}
}

// A claim from before logins were separated by namespace is never mounted:
// the run gets a new, empty claim of its namespace and signs in again. The
// old claim is left alone, and the reference's cleanup selector finds it and
// not the new one.
func TestAnOldLoginClaimIsNotMounted(t *testing.T) {
	old := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: kubernetes.AgentsNamespace, Name: oldLoginClaim,
		Labels: map[string]string{"app.kubernetes.io/managed-by": "sproozi", "sproozi.com/login": "true"}}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testTrustConfigMap(t), old).Build()
	rt := claimRuntime(testDefaultNS, testClaudeHarness)
	run := testRunForSandbox("cccccccc-0000-0000-0000-000000000402")
	name, err := newSandboxClient(c).Ensure(context.Background(), run, rt)
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: kubernetes.AgentsNamespace, Name: name}, &pod); err != nil {
		t.Fatal(err)
	}
	if claim := signInClaim(&pod); claim == oldLoginClaim {
		t.Fatalf("run mounts the claim %q from before ADR 0084", claim)
	}
	selector, err := labels.Parse(oldLoginClaims)
	if err != nil {
		t.Fatal(err)
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(context.Background(), &claims, client.InNamespace(kubernetes.AgentsNamespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		t.Fatal(err)
	}
	if len(claims.Items) != 1 || claims.Items[0].Name != oldLoginClaim {
		t.Fatalf("cleanup selector %q matches %v, want only %s", oldLoginClaims, claims.Items, oldLoginClaim)
	}
}

// A runtime may use only a sign-in Secret named for its own namespace, so a
// runtime in one namespace cannot mount another's (ADR 0084). Ordinary
// admission, the fake client and the executor's managed check share the rule.
func TestSignInSecretMustBeNamedForTheRuntimesNamespace(t *testing.T) {
	_, managed, binding := managedFixture()
	for _, tc := range []struct {
		secret  string
		allowed bool
	}{
		{teamA + ".claude-sign-in", true},
		{teamB + ".claude-sign-in", false},
		{"claude-sign-in", false},
		{teamA + "-x.claude-sign-in", false},
		{"x." + teamA + ".claude-sign-in", false},
	} {
		ordinary := testRuntime()
		ordinary.Namespace = teamA
		ordinary.Spec.ClientConfig.SignIn = &api.RuntimeSignIn{SecretName: tc.secret, Key: "token"}
		managed.Namespace = teamA
		managed.Spec.ClientConfig.SignIn = &api.RuntimeSignIn{SecretName: tc.secret, Key: "token"}
		for check, err := range map[string]error{
			"admission": (&kubernetes.FakeSandboxClient{}).ValidateRuntime(context.Background(), ordinary, nil),
			"managed":   kubernetes.ValidateManagedTemplate(managed, binding.Harness),
		} {
			if tc.allowed {
				if err != nil {
					t.Errorf("%s refused Secret %q: %v", check, tc.secret, err)
				}
				continue
			}
			if !errors.Is(err, kubernetes.ErrInvalidRuntime) || !strings.Contains(err.Error(), `"team-a."`) {
				t.Errorf("%s of Secret %q = %v, want ErrInvalidRuntime naming the prefix team-a.", check, tc.secret, err)
			}
		}
	}
}

// The claim's labels let an administrator find a namespace's logins.
func TestLoginClaimIsLabelledWithItsNamespace(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testTrustConfigMap(t)).Build()
	rt := claimRuntime(teamA, "claude")
	run := testRunForSandbox("cccccccc-0000-0000-0000-000000000403")
	run.Namespace = teamA
	if _, err := newSandboxClient(c).Ensure(context.Background(), run, rt); err != nil {
		t.Fatal(err)
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(context.Background(), &claims, client.InNamespace(kubernetes.AgentsNamespace),
		client.MatchingLabels{"sproozi.com/login": "true", "sproozi.com/login-namespace": teamA}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(claims.Items, func(c corev1.PersistentVolumeClaim) bool {
		return c.Name == "team-a.sproozi-login-claude-code-default"
	}) {
		t.Fatalf("team-a's login claims: %v", claims.Items)
	}
}

// When the create of the login's claim is refused, the claim is used if the
// login has one: admission answers before the API server sees that it exists.
// Anything else, a read the controller may not make included, reports the
// refusal as it did before the controller could read claims.
func TestEnsureUsesTheLoginsClaimWhenItsCreateIsRefused(t *testing.T) {
	t.Parallel()
	claims := corev1.Resource("persistentvolumeclaims")
	rt := claimRuntime(teamA, "claude")
	name := kubernetes.LoginClaim(rt, "")
	quota := apierrors.NewForbidden(claims, name, errors.New("exceeded quota: agents"))
	limit := apierrors.NewForbidden(claims, name, errors.New("minimum storage usage per PersistentVolumeClaim is 1Gi"))
	own := map[string]string{"sproozi.com/login": "true", kubernetes.LoginNamespaceLabel: teamA}
	for title, tc := range map[string]struct {
		refusal  error
		labels   map[string]string // nil: there is no claim
		deleting bool
		readErr  error
		used     bool
		invalid  bool
	}{
		"quota":                              {refusal: quota, labels: own, used: true},
		"LimitRange":                         {refusal: limit, labels: own, used: true},
		"no claim, quota":                    {refusal: quota},
		"no claim, LimitRange":               {refusal: limit, invalid: true},
		"claim being deleted":                {refusal: quota, labels: own, deleting: true},
		"claim without the login's labels":   {refusal: limit, labels: map[string]string{}, invalid: true},
		"claim labelled for another team":    {refusal: quota, labels: map[string]string{"sproozi.com/login": "true", kubernetes.LoginNamespaceLabel: teamB}},
		"read not permitted, quota":          {refusal: quota, labels: own, readErr: apierrors.NewForbidden(claims, "", errors.New("cannot get"))},
		"read not permitted, LimitRange":     {refusal: limit, labels: own, invalid: true, readErr: apierrors.NewForbidden(claims, "", errors.New("cannot get"))},
		"API server did not answer the read": {refusal: quota, labels: own, readErr: errors.New("connection refused")},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			objects := []client.Object{testTrustConfigMap(t)}
			if tc.labels != nil {
				claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Namespace: kubernetes.AgentsNamespace, Name: name, Labels: tc.labels}}
				if tc.deleting {
					claim.DeletionTimestamp, claim.Finalizers = new(metav1.Now()), []string{"kubernetes.io/pvc-protection"}
				}
				objects = append(objects, claim)
			}
			c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build(), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, claim := obj.(*corev1.PersistentVolumeClaim); claim {
						return tc.refusal
					}
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, claim := obj.(*corev1.PersistentVolumeClaim); claim && tc.readErr != nil {
						return tc.readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			run := testRunForSandbox("cccccccc-0000-0000-0000-000000000404")
			run.Namespace = teamA
			pod, err := newSandboxClient(c).Ensure(t.Context(), run, rt)
			if tc.used {
				if err != nil || pod == "" {
					t.Fatalf("Ensure() = %q, %v, want the Pod", pod, err)
				}
				return
			}
			if !errors.Is(err, tc.refusal) || errors.Is(err, kubernetes.ErrInvalidRuntime) != tc.invalid {
				t.Fatalf("Ensure() = %v, want the refusal %v with invalid = %v", err, tc.refusal, tc.invalid)
			}
		})
	}
}
