package envtest

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// probePod is a Pod the tests' LimitRanges and Pod Security refuse.
func probePod(ns string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "probe"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: "probe",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("256Mi")}}}}}}
}

// awaitPodAdmission waits until the API server admits, or refuses, probePod in
// ns: its admission plugins see a new configuration only through a watch.
func awaitPodAdmission(t *testing.T, ns string, admitted bool) {
	t.Helper()
	gomega.NewGomegaWithT(t).Eventually(func() bool {
		return testClient.Create(context.Background(), probePod(ns), client.DryRunAll) == nil
	}, controllerTimeout, pollInterval).Should(gomega.Equal(admitted), "probe Pod admitted in %s", ns)
}

func createLimitRange(t *testing.T, ns string, limit corev1.LimitRangeItem) {
	t.Helper()
	limits := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "small"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{limit}}}
	if err := testClient.Create(t.Context(), limits); err != nil {
		t.Fatalf("Create LimitRange error = %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), limits) })
}

// createPodWebhook registers server as a webhook that validates Pods in ns and
// must answer.
func createPodWebhook(t *testing.T, ns string, server *httptest.Server) {
	t.Helper()
	hook := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: ns},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: "policy.example.com",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &server.URL,
				CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
					Resources: []string{testPodsResource}}}},
			NamespaceSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: ns}},
			SideEffects:             ptr.To(admissionregistrationv1.SideEffectClassNone),
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := testClient.Create(t.Context(), hook); err != nil {
		t.Fatalf("Create webhook error = %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), hook) })
	awaitPodAdmission(t, ns, false)
}

// denyingWebhook denies every request with status.
func denyingWebhook(t *testing.T, status *metav1.Status) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var review admissionv1.AdmissionReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.Request == nil {
			http.Error(w, "not an AdmissionReview", http.StatusBadRequest)
			return
		}
		review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Result: status}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	}))
	t.Cleanup(server.Close)
	return server
}

// Building a sandbox tells a refusal of what the Pod asks for from a cause that
// may clear, by the errors a real API server answers with. Each case has its
// own namespace, which stands in for sproozi-agents.
func TestSandboxEnsureClassifiesTheAPIServersAnswers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		runtime func(*sprooziv1alpha1.AgentRuntime)
		cluster func(t *testing.T, ns string)
		user    string // creates as this user, who may do nothing
		refused bool
		want    string
	}{
		"missing RuntimeClass": {
			runtime: func(rt *sprooziv1alpha1.AgentRuntime) { rt.Spec.RuntimeClassName = "gvisorr" },
			refused: true, want: `RuntimeClass "gvisorr" not found`,
		},
		"missing PriorityClass": {
			runtime: func(rt *sprooziv1alpha1.AgentRuntime) { rt.Spec.PodTemplate.Spec.PriorityClassName = "urgent" },
			refused: true, want: "no PriorityClass with name urgent was found",
		},
		"LimitRange": {
			cluster: func(t *testing.T, ns string) {
				createLimitRange(t, ns, corev1.LimitRangeItem{Type: corev1.LimitTypeContainer,
					Max: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}})
			},
			refused: true, want: "maximum cpu usage per Container is 100m",
		},
		"Pod Security": {
			runtime: func(rt *sprooziv1alpha1.AgentRuntime) {
				rt.Spec.PodTemplate.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080}}
			},
			cluster: func(t *testing.T, ns string) {
				labels := client.RawPatch(types.MergePatchType,
					[]byte(`{"metadata":{"labels":{"pod-security.kubernetes.io/enforce":"restricted"}}}`))
				namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
				if err := testClient.Patch(t.Context(), namespace, labels); err != nil {
					t.Fatal(err)
				}
				awaitPodAdmission(t, ns, false)
			},
			refused: true, want: "violates PodSecurity",
		},
		"webhook denial": {
			cluster: func(t *testing.T, ns string) {
				createPodWebhook(t, ns, denyingWebhook(t, &metav1.Status{Code: http.StatusForbidden, Message: "no"}))
			},
			refused: true, want: "denied the request: no",
		},
		"webhook denial without a reason": {
			cluster: func(t *testing.T, ns string) { createPodWebhook(t, ns, denyingWebhook(t, nil)) },
			refused: true, want: "denied the request without explanation",
		},
		"webhook unreachable": {
			cluster: func(t *testing.T, ns string) {
				server := denyingWebhook(t, nil)
				server.Close()
				createPodWebhook(t, ns, server)
			},
			want: "failed calling webhook",
		},
		"login claim over a LimitRange": {
			runtime: func(rt *sprooziv1alpha1.AgentRuntime) {
				rt.Spec.ClientConfig.Harness = "claude-code"
				rt.Spec.ClientConfig.SignIn = &sprooziv1alpha1.RuntimeSignIn{Claims: &sprooziv1alpha1.RuntimeLoginClaims{}}
			},
			cluster: func(t *testing.T, ns string) {
				createLimitRange(t, ns, corev1.LimitRangeItem{Type: corev1.LimitTypePersistentVolumeClaim,
					Max: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}})
			},
			refused: true, want: "the API server refused the login claim",
		},
		"no permission": {user: "nobody", want: `User "nobody" cannot create resource "pods"`},
		"quota not yet counted": {
			cluster: func(t *testing.T, ns string) {
				quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "agents"},
					Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")}}}
				if err := testClient.Create(t.Context(), quota); err != nil {
					t.Fatal(err)
				}
				// The quota controller, which envtest does not run, copies the
				// limits to status and then counts what is used.
				quota.Status.Hard = quota.Spec.Hard
				if err := testClient.Status().Update(t.Context(), quota); err != nil {
					t.Fatal(err)
				}
				awaitPodAdmission(t, ns, false)
			},
			want: "status unknown for quota",
		},
		"namespace terminating": {
			cluster: func(t *testing.T, ns string) {
				if err := testClient.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
					t.Fatal(err)
				}
				awaitPodAdmission(t, ns, false)
			},
			want: "because it is being terminated",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ns := newNamespace(t)
			rt := validAgentRuntime(ns)
			if tc.runtime != nil {
				tc.runtime(rt)
			}
			if tc.cluster != nil {
				tc.cluster(t, ns)
			}
			config := rest.CopyConfig(testConfig)
			config.Impersonate.UserName = tc.user
			creator, err := client.NewWithWatch(config, client.Options{Scheme: testScheme})
			if err != nil {
				t.Fatal(err)
			}
			reader, err := client.NewWithWatch(testConfig, client.Options{Scheme: testScheme})
			if err != nil {
				t.Fatal(err)
			}
			c := interceptor.NewClient(reader, interceptor.Funcs{
				Create: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetNamespace(ns)
					return creator.Create(ctx, obj, opts...)
				},
			})
			run := &sprooziv1alpha1.AgentRun{
				ObjectMeta: metav1.ObjectMeta{Name: "refused", Namespace: ns, UID: types.UID("refused-" + ns)},
				Status: sprooziv1alpha1.AgentRunStatus{
					Identity: sprooziv1alpha1.AgentRunIdentity{ServiceAccountName: "refused"}},
			}
			_, err = k8sresources.NewPodSandboxClient(c, c).WithGatewayResolver(testGatewayResolver).Ensure(t.Context(), run, rt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Ensure() = %v, want an error with %q", err, tc.want)
			}
			if refused := errors.Is(err, k8sresources.ErrInvalidRuntime); refused != tc.refused {
				t.Fatalf("refused = %v, want %v: %v", refused, tc.refused, err)
			}
		})
	}
}

// createRuntimeAndTemplate adds the fixture runtime, edited by edit, and a
// template for it, both called name.
func createRuntimeAndTemplate(t *testing.T, c client.Client, ctx context.Context, ns, name string,
	edit func(*sprooziv1alpha1.AgentRuntime),
) *sprooziv1alpha1.AgentRuntime {
	t.Helper()
	rt := validAgentRuntime(ns)
	rt.Name = name
	edit(rt)
	if err := c.Create(ctx, rt); err != nil {
		t.Fatalf("Create runtime %s error = %v", name, err)
	}
	tmpl := validAgentTemplate(ns)
	tmpl.Name = name
	tmpl.Spec.RuntimeRef.Name = name
	if err := c.Create(ctx, tmpl); err != nil {
		t.Fatalf("Create template %s error = %v", name, err)
	}
	return rt
}

func readyCondition(t *testing.T, ctx context.Context, run *sprooziv1alpha1.AgentRun) (
	sprooziv1alpha1.AgentRun, metav1.Condition,
) {
	t.Helper()
	var live sprooziv1alpha1.AgentRun
	if err := testClient.Get(ctx, client.ObjectKeyFromObject(run), &live); err != nil {
		t.Fatalf("Get %s error = %v", run.Name, err)
	}
	ready := apimeta.FindStatusCondition(live.Status.Conditions, "Ready")
	if ready == nil {
		return live, metav1.Condition{}
	}
	return live, *ready
}

// A run whose Pod admission denies fails with the API server's message and
// gives up its place under its policy's cap. Before, it stayed Running and
// Ready with no Pod, and every later run waited behind it.
func TestAgentRunControllerFailsRunWhosePodAdmissionDenies(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    func(*sprooziv1alpha1.AgentRuntime)
		cluster func(t *testing.T)
		want    string
	}{
		"missing-runtimeclass": {
			edit: func(rt *sprooziv1alpha1.AgentRuntime) { rt.Spec.RuntimeClassName = "gvisorr" },
			want: `RuntimeClass "gvisorr" not found`,
		},
		"limitrange": {
			edit: func(rt *sprooziv1alpha1.AgentRuntime) {
				rt.Spec.PodTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("256Mi")
			},
			cluster: func(t *testing.T) {
				// Cleanup runs last to first: the LimitRange is gone, and seen
				// to be, before the next test needs a Pod.
				t.Cleanup(func() { awaitPodAdmission(t, k8sresources.AgentsNamespace, true) })
				createLimitRange(t, k8sresources.AgentsNamespace, corev1.LimitRangeItem{Type: corev1.LimitTypeContainer,
					Min: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}})
				awaitPodAdmission(t, k8sresources.AgentsNamespace, false)
			},
			want: "minimum memory usage per Container is 512Mi",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, ctx, ns := startAgentRunController(t)
			g := gomega.NewGomegaWithT(t)
			createControllerFixtures(t, c, ctx, ns)
			setPolicyCap(t, c, ctx, ns, ptr.To(int32(1)))
			createRuntimeAndTemplate(t, c, ctx, ns, name, tc.edit)
			if tc.cluster != nil {
				tc.cluster(t)
			}

			denied := validAgentRun("denied", ns)
			denied.Spec.TemplateRef.Name = name
			createRun(t, c, ctx, denied)
			waitForPhase(g, c, ctx, denied, "run whose Pod admission denies should fail", sprooziv1alpha1.AgentRunPhaseFailed)
			_, ready := readyCondition(t, ctx, denied)
			if ready.Reason != "RuntimeInvalid" || !strings.Contains(ready.Message, tc.want) {
				t.Fatalf("Ready condition = %#v, want RuntimeInvalid with %q", ready, tc.want)
			}

			next := validAgentRun("next", ns)
			createRun(t, c, ctx, next)
			g.Eventually(func() string {
				live, _ := readyCondition(t, ctx, next)
				return live.Status.Identity.SandboxName
			}, controllerTimeout, pollInterval).ShouldNot(gomega.BeEmpty(), "the failed run should free the policy's only place")
		})
	}
}

// waitingForLostGateway starts a run whose gateway does not resolve, and waits
// until it says so.
func waitingForLostGateway(t *testing.T, c client.Client, ctx context.Context, ns string) (
	*sprooziv1alpha1.AgentRuntime, *sprooziv1alpha1.AgentRun,
) {
	t.Helper()
	g := gomega.NewGomegaWithT(t)
	createControllerFixtures(t, c, ctx, ns)
	rt := createRuntimeAndTemplate(t, c, ctx, ns, "lost-gateway", func(rt *sprooziv1alpha1.AgentRuntime) {
		rt.Spec.GatewayEndpoint = "https://" + lostGatewayHost + ":8443"
	})
	run := validAgentRun("lost-gateway", ns)
	run.Spec.TemplateRef.Name = rt.Name
	createRun(t, c, ctx, run)
	g.Eventually(func() string {
		_, ready := readyCondition(t, ctx, run)
		return ready.Reason
	}, controllerTimeout, pollInterval).Should(gomega.Equal("SandboxNotCreated"))
	live, ready := readyCondition(t, ctx, run)
	if live.Status.Phase != sprooziv1alpha1.AgentRunPhaseRunning || ready.Status != metav1.ConditionFalse ||
		!strings.Contains(ready.Message, "resolve gateway host "+lostGatewayHost) {
		t.Fatalf("phase %s, Ready %#v; want Running, not Ready, with the lookup's error", live.Status.Phase, ready)
	}
	return rt, run
}

// A run whose gateway does not resolve stays active and says why, is not
// retried without pause although the error text differs on every attempt, and
// is Ready once the gateway resolves and its Pod exists.
func TestAgentRunControllerSaysWhyAPodIsNotCreatedAndRecovers(t *testing.T) {
	c, ctx, ns := startAgentRunController(t)
	g := gomega.NewGomegaWithT(t)
	_, run := waitingForLostGateway(t, c, ctx, ns)

	// The shortest backoff is 5 seconds, and creation events may add a few
	// attempts; a retry woken by its own status write makes hundreds.
	before := lostGatewayLookups.Load()
	g.Consistently(func() int32 { return lostGatewayLookups.Load() - before }, 3*time.Second, pollInterval).
		Should(gomega.BeNumerically("<=", 3), "lookups while waiting")

	lostGatewayFound.Store(true)
	t.Cleanup(func() { lostGatewayFound.Store(false) })
	var live sprooziv1alpha1.AgentRun
	var ready metav1.Condition
	g.Eventually(func() string {
		live, ready = readyCondition(t, ctx, run)
		return live.Status.Identity.SandboxName
	}, controllerTimeout, pollInterval).ShouldNot(gomega.BeEmpty(), "the Pod should be created once the gateway resolves")
	if ready.Status != metav1.ConditionTrue || ready.Reason != "Running" {
		t.Fatalf("Ready = %#v, want True/Running once the Pod exists", ready)
	}
}

// Correcting the runtime of a run that waits for its Pod cannot rescue that
// run: its agent contract, written at the first attempt, is immutable. The run
// fails and says to submit a new one, rather than hold its place for ever.
func TestAgentRunControllerFailsAWaitingRunWhoseRuntimeChanges(t *testing.T) {
	c, ctx, ns := startAgentRunController(t)
	g := gomega.NewGomegaWithT(t)
	rt, run := waitingForLostGateway(t, c, ctx, ns)

	rt.Spec.GatewayEndpoint = validAgentRuntime(ns).Spec.GatewayEndpoint
	if err := testClient.Update(ctx, rt); err != nil {
		t.Fatalf("Update runtime error = %v", err)
	}
	waitForPhase(g, c, ctx, run, "run whose contract is out of date should fail", sprooziv1alpha1.AgentRunPhaseFailed)
	_, ready := readyCondition(t, ctx, run)
	if ready.Reason != "RuntimeInvalid" || !strings.Contains(ready.Message, "submit a new run") {
		t.Fatalf("Ready = %#v, want RuntimeInvalid that says to submit a new run", ready)
	}
}
