/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	corev1 "k8s.io/api/core/v1"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/controller"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"

	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// testNS is the namespace used across reconciler unit tests.
const testNS = "default"

// runOne is the fixture AgentRun name; managedValue enables a managed template.
const (
	runOne       = "run1"
	managedValue = "true"
)

// testPolicy is the fixture AgentPolicy name.
const testPolicy = "sre"

// newScheme builds a runtime scheme with the sproozi types plus the built-in
// Kubernetes types (corev1/rbacv1/networkingv1) needed by the identity provisioning
// helpers in internal/runtime/kubernetes.

// Registration fixtures shared by the managed-session tests.
const (
	testPrincipal   = "alice"
	testNativeUUID  = "12345678-1234-1234-1234-123456789abc"
	testOperationID = "run-1"
	testSessionID   = "spr-1"
)

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = sprooziv1alpha1.AddToScheme(s)
	_ = clientgoscheme.AddToScheme(s)
	_ = networkingv1.AddToScheme(s)
	return s
}

// newClientBuilder returns a fake client builder that, like the API server,
// can select AgentRuns by their phase, as admission does.
func newClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(newScheme()).
		WithIndex(&sprooziv1alpha1.AgentRun{}, controller.AgentRunPhaseField, func(obj client.Object) []string {
			return []string{string(obj.(*sprooziv1alpha1.AgentRun).Status.Phase)}
		})
}

// fixtures creates the prerequisite AgentRuntime, AgentPolicy, and AgentTemplate.
func fixtures() []client.Object {
	allowPrivEsc, readOnly, nonRoot := false, true, true
	rt := &sprooziv1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: "codex", Namespace: testNS},
		Spec: sprooziv1alpha1.AgentRuntimeSpec{

			EphemeralWorkspace: sprooziv1alpha1.EphemeralWorkspaceSpec{SizeLimit: resource.MustParse("2Gi")},

			PodTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{AutomountServiceAccountToken: ptr.To(false), Containers: []corev1.Container{{Name: "agent", Image: "ghcr.io/openai/codex@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			}, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &allowPrivEsc, ReadOnlyRootFilesystem: &readOnly, RunAsNonRoot: &nonRoot, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}}}, SecurityContext: &corev1.
						PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532)),
				FSGroup: ptr.To(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			}},
			WorkloadContainers: []string{"agent"}, GatewayEndpoint: "https://sproozi-gateway.sproozi-system.svc:8443",
		},
	}
	pol := &sprooziv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: testPolicy, Namespace: testNS, Generation: 1},
		Spec: sprooziv1alpha1.AgentPolicySpec{
			AllowedCapabilities: []sprooziv1alpha1.CapabilityKind{
				sprooziv1alpha1.CapabilityKubernetesRead,
				sprooziv1alpha1.CapabilityGitHubPullRequest,
			},
			KubernetesRead:       sprooziv1alpha1.KubernetesReadScope{Namespaces: []string{"demo"}, Resources: []sprooziv1alpha1.KubernetesReadResource{"pods"}},
			GitHubPullRequest:    sprooziv1alpha1.GitHubPullRequestScope{Repositories: []string{"andrewmccall/home-ops"}, AllowedBaseBranches: []string{"main"}},
			EgressProfiles:       []string{"go-modules"},
			Budgets:              map[sprooziv1alpha1.CapabilityKind]sprooziv1alpha1.EndpointBudget{sprooziv1alpha1.CapabilityModelInference: {MaxUnits: 100_000, MaxCostMicros: 500_000}},
			ResourceBounds:       sprooziv1alpha1.ResourceBounds{Max: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
			MaxExecutionDuration: metav1.Duration{Duration: time.Hour},
			RetentionTTL:         metav1.Duration{Duration: 30 * 24 * time.Hour},
		},
	}
	tmpl := &sprooziv1alpha1.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "sre-remediation", Namespace: testNS},
		Spec: sprooziv1alpha1.AgentTemplateSpec{
			RuntimeRef:     sprooziv1alpha1.AgentRuntimeReference{Name: "codex"},
			PolicyRef:      sprooziv1alpha1.AgentPolicyReference{Name: testPolicy},
			Instructions:   "Investigate and fix.",
			EgressProfiles: []string{"go-modules"},
		},
	}
	return []client.Object{rt, pol, tmpl}
}

func newRun(name string) *sprooziv1alpha1.AgentRun {
	return &sprooziv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNS,
			UID:       types.UID("test-uid-" + name),
		},
		Spec: sprooziv1alpha1.AgentRunSpec{
			TemplateRef:  sprooziv1alpha1.AgentTemplateReference{Name: "sre-remediation"},
			Task:         "Investigate crash.",
			Capabilities: []sprooziv1alpha1.CapabilityKind{sprooziv1alpha1.CapabilityKubernetesRead},
		},
	}
}

func reconcileRun(t *testing.T, c client.Client, name string) (ctrl.Result, error) {
	t.Helper()
	r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: &k8sresources.FakeSandboxClient{}}
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: testNS},
	})
}

// newReconcilerWithSandbox returns a reconciler wired with the given SandboxClient.
func newReconcilerWithSandbox(sc k8sresources.SandboxClient, objs ...client.Object) (*controller.AgentRunReconciler, client.Client) {
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()
	r := &controller.AgentRunReconciler{
		Client:        c,
		APIReader:     c,
		SandboxClient: sc,
	}
	return r, c
}

// driveToRunning runs 3 reconcile cycles to get a run from "" → Queued → Admitted → Running.
// The sandbox is NOT yet created after this call; the first handleRunning invocation
// (reconcile 4) is what calls ensureSandbox.
func driveToRunning(t *testing.T, r *controller.AgentRunReconciler, name string) {
	t.Helper()
	for i := range 3 {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: testNS},
		}); err != nil {
			t.Fatalf("reconcile %d error: %v", i+1, err)
		}
	}
}

func getRun(t *testing.T, c client.Client, name string) sprooziv1alpha1.AgentRun {
	t.Helper()
	var run sprooziv1alpha1.AgentRun
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNS}, &run); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	return run
}

// assertReadyMessage checks that the Ready condition carries the reason and a
// user-facing message containing every fragment.
func assertReadyMessage(t *testing.T, c client.Client, name, reason string, fragments ...string) {
	t.Helper()
	run := getRun(t, c, name)
	ready := apimeta.FindStatusCondition(run.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != reason || ready.Message == "" {
		t.Fatalf("Ready condition = %#v, want reason %q with a message", ready, reason)
	}
	for _, fragment := range fragments {
		if !strings.Contains(ready.Message, fragment) {
			t.Fatalf("Ready message %q does not contain %q", ready.Message, fragment)
		}
	}
}

func getPhase(t *testing.T, c client.Client, name string) sprooziv1alpha1.AgentRunPhase {
	t.Helper()
	return getRun(t, c, name).Status.Phase
}

func TestReconcilerNewRunBecomesQueued(t *testing.T) {
	t.Parallel()

	objs := append(fixtures(), newRun(runOne))
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseQueued {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseQueued)
	}
	queued := getRun(t, c, runOne)
	if !controllerutil.ContainsFinalizer(&queued, "sproozi.com/agentrun-cleanup") {
		t.Fatal("active AgentRun must retain cleanup finalizer")
	}
}

func TestReconcilerQueuedRunAdmittedWhenNoActiveRun(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	got := getRun(t, c, runOne)
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseAdmitted {
		t.Errorf("phase = %q, want %q", got.Status.Phase, sprooziv1alpha1.AgentRunPhaseAdmitted)
	}
	if got.Status.StartedAt == nil {
		t.Error("StartedAt should be set when run is admitted")
	}
}

// The informer cache can lag the reconciler's own admission write. A cached
// list that still shows the admitted run as Queued must not let a run that
// sorts ahead of it take the last place under a cap as well.
func TestReconcilerQueuedRunIgnoresStaleCacheForCap(t *testing.T) {
	t.Parallel()

	// Equal creation timestamps: "a-queued" sorts first by name.
	admitted := newRun("z-admitted")
	admitted.Status.Phase = sprooziv1alpha1.AgentRunPhaseAdmitted
	queued := newRun("a-queued")
	queued.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	live := newClientBuilder().
		WithObjects(append(fixtures(), admitted, queued)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()
	stale := interceptor.NewClient(live, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if runs, ok := list.(*sprooziv1alpha1.AgentRunList); ok {
				for i := range runs.Items {
					if runs.Items[i].Name == admitted.Name {
						runs.Items[i].Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
					}
				}
			}
			return nil
		},
	})
	r := &controller.AgentRunReconciler{Client: stale, APIReader: live, SandboxClient: &k8sresources.FakeSandboxClient{}, MaxActiveRuns: 1}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: queued.Name, Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, live, queued.Name); phase != sprooziv1alpha1.AgentRunPhaseQueued {
		t.Fatalf("%s phase = %q, want Queued while %s fills the cap", queued.Name, phase, admitted.Name)
	}
}

func TestReconcilerQueuedRunStaysQueuedAtGlobalCap(t *testing.T) {
	t.Parallel()

	run1 := newRun(runOne)
	run1.Status.Phase = sprooziv1alpha1.AgentRunPhaseAdmitted
	run2 := newRun("run2")
	run2.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(fixtures(), run1, run2)...)
	r.MaxActiveRuns = 1

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: run2.Name, Namespace: testNS}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, c, "run2"); phase != sprooziv1alpha1.AgentRunPhaseQueued {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseQueued)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want a fallback poll", result.RequeueAfter)
	}
	assertReadyMessage(t, c, "run2", "WaitingForConcurrencyCap", "cluster cap 1")
}

// runListReader counts the AgentRuns that live lists return, and the finished
// ones among them.
type runListReader struct {
	client.Reader
	read, finished int
}

func (r *runListReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := r.Reader.List(ctx, list, opts...)
	if runs, ok := list.(*sprooziv1alpha1.AgentRunList); ok {
		r.read += len(runs.Items)
		for i := range runs.Items {
			if runs.Items[i].Status.Phase.IsTerminal() {
				r.finished++
			}
		}
	}
	return err
}

// Admission reads the live queue and active runs, never the finished runs a
// cluster retains. Each queued reconcile used to list every AgentRun live, so
// one wake of the queue read queued x retained runs.
func TestReconcilerQueuedRunDoesNotReadFinishedRuns(t *testing.T) {
	t.Parallel()

	const retained, queued = 100, 10
	objs := fixtures()
	for i := range retained {
		run := newRun(fmt.Sprintf("done-%d", i))
		run.Status.Phase = []sprooziv1alpha1.AgentRunPhase{
			sprooziv1alpha1.AgentRunPhaseSucceeded, sprooziv1alpha1.AgentRunPhaseFailed,
			sprooziv1alpha1.AgentRunPhaseTimedOut, sprooziv1alpha1.AgentRunPhaseCancelled,
		}[i%4]
		objs = append(objs, run)
	}
	active := newRun("active")
	active.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	active.Status.PolicyName = testPolicy
	objs = append(objs, active)
	for i := range queued {
		run := newRun(fmt.Sprintf("q-%d", i))
		run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
		objs = append(objs, run)
	}
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, objs...)
	r.MaxActiveRuns = 1
	reader := &runListReader{Reader: r.APIReader}
	r.APIReader = reader

	// One wake of every queued run: a policy edit, a run ending or the poll.
	for i := range queued {
		name := fmt.Sprintf("q-%d", i)
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNS}}); err != nil {
			t.Fatal(err)
		}
		if phase := getPhase(t, c, name); phase != sprooziv1alpha1.AgentRunPhaseQueued {
			t.Fatalf("%s phase = %q, want it held by the cluster cap", name, phase)
		}
	}
	t.Logf("one queue wake read %d AgentRuns, %d of them finished", reader.read, reader.finished)
	if reader.finished != 0 || reader.read > queued*(queued+1) {
		t.Errorf("one queue wake read %d AgentRuns, %d of them finished; want at most %d and none finished",
			reader.read, reader.finished, queued*(queued+1))
	}
}

func TestReconcilerQueuedRunAdmittedAlongsideActiveRunWithoutCap(t *testing.T) {
	t.Parallel()

	run1 := newRun(runOne)
	run1.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	run1.Status.PolicyName = testPolicy
	run2 := newRun("run2")
	run2.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(append(fixtures(), run1, run2)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, "run2"); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got := getRun(t, c, "run2")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseAdmitted {
		t.Fatalf("phase = %q, want Admitted with no cap configured", got.Status.Phase)
	}
	if got.Status.PolicyName != testPolicy {
		t.Fatalf("status.policyName = %q, want sre recorded at admission", got.Status.PolicyName)
	}
}

// secondPolicy adds an AgentPolicy and AgentTemplate named name, copied from
// the fixtures, with the given cap.
func secondPolicy(name string, maxActiveRuns *int32) []client.Object {
	objs := fixtures()
	pol := objs[1].(*sprooziv1alpha1.AgentPolicy)
	pol.Name = name
	pol.Spec.MaxActiveRuns = maxActiveRuns
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Name = name
	tmpl.Spec.PolicyRef.Name = name
	return []client.Object{pol, tmpl}
}

// A policy whose cap is full must not block a later run under another policy.
func TestReconcilerPolicyCapDoesNotBlockOtherPolicies(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxActiveRuns = ptr.To(int32(1))
	objs = append(objs, secondPolicy("other", ptr.To(int32(1)))...)
	active := newRun("a-active")
	active.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	active.Status.PolicyName = testPolicy
	head := newRun("a-head")
	head.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	head.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	later := newRun("b-later")
	later.Spec.TemplateRef.Name = "other"
	later.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	later.CreationTimestamp = metav1.NewTime(time.Now())
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(objs, active, head, later)...)

	for _, name := range []string{"a-head", "b-later"} {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNS}}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
	}
	if phase := getPhase(t, c, "a-head"); phase != sprooziv1alpha1.AgentRunPhaseQueued {
		t.Fatalf("a-head phase = %q, want Queued behind the sre policy cap", phase)
	}
	assertReadyMessage(t, c, "a-head", "WaitingForConcurrencyCap", "policy cap 1 (AgentPolicy sre) reached")
	if got := getRun(t, c, "b-later"); got.Status.Phase != sprooziv1alpha1.AgentRunPhaseAdmitted || got.Status.PolicyName != "other" {
		t.Fatalf("b-later = phase %q policy %q, want Admitted under other", got.Status.Phase, got.Status.PolicyName)
	}
}

// Active runs count against the policy recorded at admission, not the policy
// their template references now.
func TestReconcilerCountsRecordedPolicyAfterTemplateRepointed(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxActiveRuns = ptr.To(int32(1))
	// The fixture template is re-pointed to an uncapped policy after run1 was
	// admitted under sre; a second template still uses sre.
	objs[2].(*sprooziv1alpha1.AgentTemplate).Spec.PolicyRef.Name = "uncapped"
	uncapped := secondPolicy("uncapped", nil)[0]
	sreTemplate := fixtures()[2].(*sprooziv1alpha1.AgentTemplate)
	sreTemplate.Name = "sre-second"
	active := newRun(runOne)
	active.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	active.Status.PolicyName = testPolicy
	queued := newRun("run2")
	queued.Spec.TemplateRef.Name = "sre-second"
	queued.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(objs, uncapped, sreTemplate, active, queued)...)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "run2", Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, c, "run2"); phase != sprooziv1alpha1.AgentRunPhaseQueued {
		t.Fatalf("run2 phase = %q, want Queued: run1 still counts against sre", phase)
	}
	assertReadyMessage(t, c, "run2", "WaitingForConcurrencyCap", "policy cap 1 (AgentPolicy sre) reached")
}

// Re-pointing a running run's template to another policy fails the run closed:
// it counts against the policy it was admitted under, so the new policy's cap
// would not limit it. Its sandbox is released as for any terminal run.
func TestReconcilerRunningRunFailsWhenTemplateRepointed(t *testing.T) {
	t.Parallel()

	const runName, repointedPolicy = "repointed-run", "repointed"
	sc := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
	run := newRun(runName)
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), secondPolicy(repointedPolicy, nil)[0], run)...)
	driveToRunning(t, r, runName)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: runName, Namespace: testNS}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if got := getRun(t, c, runName); got.Status.Phase != sprooziv1alpha1.AgentRunPhaseRunning || got.Status.Identity.SandboxName == "" {
		t.Fatalf("run1 = phase %q sandbox %q, want Running with a sandbox", got.Status.Phase, got.Status.Identity.SandboxName)
	}

	var tmpl sprooziv1alpha1.AgentTemplate
	if err := c.Get(context.Background(), types.NamespacedName{Name: run.Spec.TemplateRef.Name, Namespace: testNS}, &tmpl); err != nil {
		t.Fatal(err)
	}
	tmpl.Spec.PolicyRef.Name = repointedPolicy
	if err := c.Update(context.Background(), &tmpl); err != nil {
		t.Fatal(err)
	}
	for range 2 { // fail, then release
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile error: %v", err)
		}
	}
	if phase := getPhase(t, c, runName); phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Fatalf("phase = %q, want Failed", phase)
	}
	assertReadyMessage(t, c, runName, "PolicyChanged",
		"AgentTemplate sre-remediation now references AgentPolicy repointed, but this run was admitted under AgentPolicy sre; submit a new run")
	if want := []string{k8sresources.RunName(run.UID)}; !slices.Equal(sc.Deleted, want) {
		t.Fatalf("deleted sandboxes = %v, want %v", sc.Deleted, want)
	}
}

// A queued run is admitted under its template's current policy, whatever it
// was when the run was created.
func TestReconcilerQueuedRunUsesRepointedTemplatePolicy(t *testing.T) {
	t.Parallel()

	const runName, repointedPolicy = "queued-run", "repointed"
	objs := fixtures()
	objs[2].(*sprooziv1alpha1.AgentTemplate).Spec.PolicyRef.Name = repointedPolicy
	run := newRun(runName)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(objs, secondPolicy(repointedPolicy, nil)[0], run)...)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: runName, Namespace: testNS}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if got := getRun(t, c, runName); got.Status.Phase != sprooziv1alpha1.AgentRunPhaseAdmitted || got.Status.PolicyName != repointedPolicy {
		t.Fatalf("run1 = phase %q policy %q, want Admitted under repointed", got.Status.Phase, got.Status.PolicyName)
	}
}

// A run admitted before status.policyName existed is counted through its
// template's current policy.
func TestReconcilerCountsLegacyActiveRunThroughTemplate(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxActiveRuns = ptr.To(int32(1))
	active := newRun(runOne)
	active.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	queued := newRun("run2")
	queued.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(objs, active, queued)...)

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "run2", Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	assertReadyMessage(t, c, "run2", "WaitingForConcurrencyCap", "policy cap 1 (AgentPolicy sre) reached")
}

// A ResourceQuota rejection keeps the run active with reason QuotaExceeded and
// a bounded retry, writes the condition once, and clears it when the Pod is
// created.
func TestReconcilerQuotaRejectionWaitsAndRetries(t *testing.T) {
	t.Parallel()

	quotaErr := apierrors.NewForbidden(corev1.Resource("pods"), "sandbox",
		errors.New("exceeded quota: agents, requested: pods=1, used: pods=2, limited: pods=2"))
	sandbox := &k8sresources.FakeSandboxClient{EnsureErr: quotaErr, Status: k8sresources.SandboxStatusRunning}
	r, c := newReconcilerWithSandbox(sandbox, append(fixtures(), newRun(runOne))...)
	driveToRunning(t, r, runOne)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}

	result, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter < 5*time.Second || result.RequeueAfter > time.Minute {
		t.Fatalf("RequeueAfter = %v, want a bounded backoff", result.RequeueAfter)
	}
	got := getRun(t, c, runOne)
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseRunning {
		t.Fatalf("phase = %q, want the run kept active", got.Status.Phase)
	}
	assertReadyMessage(t, c, runOne, "QuotaExceeded", "exceeded quota: agents")

	// A retry that is rejected again must not write status, or each write
	// would trigger the next reconcile at once.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("retry Reconcile() error = %v", err)
	}
	if again := getRun(t, c, runOne); again.ResourceVersion != got.ResourceVersion {
		t.Fatalf("resourceVersion changed from %s to %s on a repeated rejection", got.ResourceVersion, again.ResourceVersion)
	}

	sandbox.EnsureErr = nil
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile() after quota freed error = %v", err)
	}
	created := getRun(t, c, runOne)
	ready := apimeta.FindStatusCondition(created.Status.Conditions, "Ready")
	if created.Status.Identity.SandboxName == "" || ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "Running" {
		t.Fatalf("after quota freed: sandbox %q, Ready %#v; want a sandbox and Ready=True/Running", created.Status.Identity.SandboxName, ready)
	}
}

// A cause that may clear, met anywhere before the sandbox Pod exists, keeps
// the run active and retried with the cause in its Ready condition, which is
// True again once the Pod is created. Before, the run stayed Ready with no
// Pod, and only the controller log said why.
func TestReconcilerSaysWhyTheSandboxPodIsNotCreated(t *testing.T) {
	t.Parallel()

	denied := func(kind string) error {
		return apierrors.NewForbidden(corev1.Resource(kind), "", errors.New("User cannot create it"))
	}
	for name, tc := range map[string]struct {
		refuse    client.Object // creating one fails with err; nil fails the sandbox client
		err       error
		reconcile int
		phase     sprooziv1alpha1.AgentRunPhase
	}{
		"gateway does not resolve": {err: errors.New("resolve gateway host gatewy: lookup gatewy: no such host"),
			reconcile: 4, phase: sprooziv1alpha1.AgentRunPhaseRunning},
		"Pod create not permitted": {err: denied("pods"), reconcile: 4, phase: sprooziv1alpha1.AgentRunPhaseRunning},
		"agent contract": {refuse: &corev1.ConfigMap{}, err: denied("configmaps"),
			reconcile: 4, phase: sprooziv1alpha1.AgentRunPhaseRunning},
		"ServiceAccount": {refuse: &corev1.ServiceAccount{}, err: denied("serviceaccounts"),
			reconcile: 3, phase: sprooziv1alpha1.AgentRunPhaseAdmitted},
		"NetworkPolicy": {refuse: &networkingv1.NetworkPolicy{}, err: denied("networkpolicies"),
			reconcile: 3, phase: sprooziv1alpha1.AgentRunPhaseAdmitted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sandbox := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
			var refuse client.Object
			if refuse = tc.refuse; refuse == nil {
				sandbox.EnsureErr = tc.err
			}
			c := newClientBuilder().WithObjects(append(fixtures(), newRun(runOne))...).
				WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if refuse != nil && fmt.Sprintf("%T", obj) == fmt.Sprintf("%T", refuse) {
							return tc.err
						}
						return c.Create(ctx, obj, opts...)
					},
				}).Build()
			r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: sandbox}
			reconcileTimes(t, r, runOne, tc.reconcile)

			waiting := getRun(t, c, runOne)
			if waiting.Status.Phase != tc.phase {
				t.Fatalf("phase = %q, want %q", waiting.Status.Phase, tc.phase)
			}
			assertReadyMessage(t, c, runOne, "SandboxNotCreated", tc.err.Error())
			if ready := apimeta.FindStatusCondition(waiting.Status.Conditions, "Ready"); ready.Status != metav1.ConditionFalse {
				t.Fatalf("Ready = %s, want False", ready.Status)
			}

			// A retry that fails the same way writes nothing.
			result, err := reconcileNamed(r, runOne)
			if err != nil {
				t.Fatalf("retry Reconcile() error = %v", err)
			}
			if result.RequeueAfter < 5*time.Second || result.RequeueAfter > time.Minute {
				t.Fatalf("RequeueAfter = %v, want a bounded backoff", result.RequeueAfter)
			}
			if again := getRun(t, c, runOne); again.ResourceVersion != waiting.ResourceVersion {
				t.Fatalf("an unchanged cause was written again: resourceVersion %s, then %s", waiting.ResourceVersion, again.ResourceVersion)
			}

			sandbox.EnsureErr, refuse = nil, nil
			reconcileTimes(t, r, runOne, 5-tc.reconcile)
			created := getRun(t, c, runOne)
			ready := apimeta.FindStatusCondition(created.Status.Conditions, "Ready")
			if created.Status.Identity.SandboxName == "" || ready.Status != metav1.ConditionTrue || ready.Reason != "Running" {
				t.Fatalf("after the cause cleared: sandbox %q, Ready %#v; want a sandbox and Ready=True/Running",
					created.Status.Identity.SandboxName, ready)
			}
		})
	}
}

// The wait for a sandbox Pod still ends at the run's deadline, and the cause is
// cut to what the API accepts in a condition: a refused write would hide it.
func TestReconcilerSandboxWaitKeepsTheDeadlineAndTheMessageLimit(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxExecutionDuration = metav1.Duration{Duration: 3 * time.Second}
	sandbox := &k8sresources.FakeSandboxClient{EnsureErr: errors.New(strings.Repeat("é", 40000))}
	r, c := newReconcilerWithSandbox(sandbox, append(objs, newRun(runOne))...)
	driveToRunning(t, r, runOne)
	result, err := reconcileNamed(r, runOne)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > 3*time.Second {
		t.Fatalf("RequeueAfter = %v, want no later than the deadline", result.RequeueAfter)
	}
	run := getRun(t, c, runOne)
	if ready := apimeta.FindStatusCondition(run.Status.Conditions, "Ready"); len(ready.Message) > 32768 ||
		ready.Reason != "SandboxNotCreated" || !strings.HasSuffix(ready.Message, "... (cut)") {
		t.Fatalf("Ready reason %q with a message of %d bytes, want SandboxNotCreated and at most 32768", ready.Reason, len(ready.Message))
	}
}

func TestReconcilerQueuedRunFailsWhenTemplateMissing(t *testing.T) {
	t.Parallel()

	// Only runtime and policy; no template
	rt := fixtures()[0]
	pol := fixtures()[1]
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(rt, pol, run).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseFailed)
	}
	assertReadyMessage(t, c, runOne, "TemplateNotFound", "AgentTemplate sre-remediation", "namespace "+testNS)
}

func TestReconcilerManagedRunWithoutRegistrationFailsWithMessage(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Annotations = map[string]string{"sessions.sproozi.com/managed": managedValue}
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(append(objs, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	assertReadyMessage(t, c, runOne, "SessionBindingRejected", "Session registration", "no longer exists")
}

func TestReconcilerQueuedRunFailsWhenPolicyMissing(t *testing.T) {
	t.Parallel()

	rt := fixtures()[0]
	// Template references "sre" policy, which is not present.
	tmpl := fixtures()[2]
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(rt, tmpl, run).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseFailed)
	}
	assertReadyMessage(t, c, runOne, "PolicyNotFound", "AgentPolicy sre", "AgentTemplate sre-remediation", "namespace "+testNS)
}

func TestReconcilerQueuedRunFailsWhenRuntimeMissing(t *testing.T) {
	t.Parallel()

	pol := fixtures()[1]
	tmpl := fixtures()[2]
	// No runtime.
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(pol, tmpl, run).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseFailed)
	}
	assertReadyMessage(t, c, runOne, "RuntimeNotFound", "AgentRuntime codex", "AgentTemplate sre-remediation", "namespace "+testNS)
}

// An unlaunchable runtime must fail the run at admission. If it were admitted,
// every Pod create would fail and the run would hold a place under the cap
// until its execution deadline.
func TestReconcilerQueuedRunWithInvalidRuntimeFailsWithoutTakingCapacity(t *testing.T) {
	t.Parallel()

	const brokenName = "broken"
	objs := fixtures()
	broken := objs[0].(*sprooziv1alpha1.AgentRuntime).DeepCopy()
	broken.Name = brokenName
	broken.Spec.PodTemplate.Spec.Containers[0].Image = "ghcr.io/openai/codex:latest"
	brokenTemplate := objs[2].(*sprooziv1alpha1.AgentTemplate).DeepCopy()
	brokenTemplate.Name = brokenName
	brokenTemplate.Spec.RuntimeRef.Name = brokenName

	bad := newRun("bad")
	bad.Spec.TemplateRef.Name = brokenName
	bad.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	bad.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	good := newRun("good")
	good.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	good.CreationTimestamp = metav1.NewTime(time.Now())

	r, c := newReconcilerWithSandbox(&k8sresources.FakeSandboxClient{}, append(objs, broken, brokenTemplate, bad, good)...)
	r.MaxActiveRuns = 1
	for _, name := range []string{"bad", "good"} {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNS}}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
	}

	failed := getRun(t, c, "bad")
	ready := apimeta.FindStatusCondition(failed.Status.Conditions, "Ready")
	if failed.Status.Phase != sprooziv1alpha1.AgentRunPhaseFailed || ready == nil || ready.Reason != "RuntimeInvalid" ||
		!strings.Contains(ready.Message, `AgentRuntime broken`) || !strings.Contains(ready.Message, "digest pinned") {
		t.Fatalf("invalid runtime run = phase %q condition %#v, want Failed/RuntimeInvalid naming the runtime and problem", failed.Status.Phase, ready)
	}
	if failed.Status.StartedAt != nil {
		t.Fatal("invalid runtime run must never be admitted")
	}
	if phase := getPhase(t, c, "good"); phase != sprooziv1alpha1.AgentRunPhaseAdmitted {
		t.Fatalf("valid run phase = %q, want Admitted after the invalid run failed", phase)
	}
}

func TestReconcilerQueuedRunFailsWhenCapabilityDenied(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	// Request a capability not in the policy
	run.Spec.Capabilities = []sprooziv1alpha1.CapabilityKind{sprooziv1alpha1.CapabilityNetworkEgress}
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseFailed)
	}
}

func TestReconcilerQueuedRunCancelledWhenCancelSet(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	run.Spec.Cancel = true
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseCancelled {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseCancelled)
	}
	assertReadyMessage(t, c, runOne, "CancelRequested", "spec.cancel")
}

func TestReconcilerAdmittedRunCancelledWhenCancelSet(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	startedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseAdmitted
	run.Status.StartedAt = &startedAt
	run.Spec.Cancel = true
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseCancelled {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseCancelled)
	}
}

func TestReconcilerAdmittedRunTimedOut(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	// StartedAt was 2 hours ago; policy MaxExecutionDuration is 1 hour.
	twoHoursAgo := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseAdmitted
	run.Status.StartedAt = &twoHoursAgo
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseTimedOut {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseTimedOut)
	}
	assertReadyMessage(t, c, runOne, "MaxExecutionDurationExceeded", "execution deadline")
}

func TestReconcilerRunningRunTimedOut(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	// StartedAt was 2 hours ago; policy MaxExecutionDuration is 1 hour.
	twoHoursAgo := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	run.Status.StartedAt = &twoHoursAgo
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseTimedOut {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseTimedOut)
	}
}

// A policy without maxExecutionDuration sets no deadline: a run started two
// days ago keeps running, and the reconciler waits for Pod and policy events
// rather than requeueing at once.
func TestReconcilerRunWithoutPolicyDurationNeverTimesOut(t *testing.T) {
	t.Parallel()

	for _, phase := range []sprooziv1alpha1.AgentRunPhase{sprooziv1alpha1.AgentRunPhaseAdmitted, sprooziv1alpha1.AgentRunPhaseRunning} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			objs := fixtures()
			objs[1].(*sprooziv1alpha1.AgentPolicy).Spec.MaxExecutionDuration = metav1.Duration{}
			run := newRun(runOne)
			run.Status.Phase = phase
			twoDaysAgo := metav1.NewTime(time.Now().Add(-48 * time.Hour))
			run.Status.StartedAt = &twoDaysAgo
			c := newClientBuilder().
				WithObjects(append(objs, run)...).
				WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
				Build()

			r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusPending}}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}})
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if got := getPhase(t, c, runOne); got == sprooziv1alpha1.AgentRunPhaseTimedOut {
				t.Fatalf("phase = %q, want a run with no policy duration to keep going", got)
			}
			if result.RequeueAfter < 0 {
				t.Errorf("RequeueAfter = %s, want no negative requeue", result.RequeueAfter)
			}
		})
	}
}

func TestReconcilerRunningRunCancelledWhenCancelSet(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	run.Spec.Cancel = true
	startedAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	run.Status.StartedAt = &startedAt
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseCancelled {
		t.Errorf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseCancelled)
	}
}

func TestReconcilerTerminalRunDeletedAfterTTL(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseSucceeded
	// Completed 31 days ago; TTL is 30 days.
	past := metav1.NewTime(time.Now().Add(-31 * 24 * time.Hour))
	run.Status.CompletedAt = &past
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var got sprooziv1alpha1.AgentRun
	err := c.Get(context.Background(), types.NamespacedName{Name: runOne, Namespace: testNS}, &got)
	if err == nil {
		t.Errorf("Get() after TTL = nil error (run still exists), want not-found")
	}
}

func TestReconcilerTerminalRunNotDeletedBeforeTTL(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseSucceeded
	// Completed only 1 hour ago; TTL is 30 days.
	recent := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	run.Status.CompletedAt = &recent
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseSucceeded {
		t.Errorf("phase = %q, want Succeeded (run should still exist)", phase)
	}
}

// TestReconcilerTerminalRunNotRewrittenWhenTemplateMissing validates the C1 fix:
// a terminal run whose template is later deleted must NOT be transitioned to Failed.
func TestReconcilerTerminalRunNotRewrittenWhenTemplateMissing(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseSucceeded
	// CompletedAt is recent enough that TTL has not elapsed.
	recent := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	run.Status.CompletedAt = &recent
	// No template, policy, or runtime — they have been deleted.
	c := newClientBuilder().
		WithObjects(run).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseSucceeded {
		t.Errorf("phase = %q after template deletion; want Succeeded (terminal runs must not be rewritten)", phase)
	}
}

func TestReconcilerIdentityCreatedOnAdmit(t *testing.T) {
	t.Parallel()

	run := newRun("run-identity-1")
	objs := append(fixtures(), run)
	c := newClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	// First reconcile: "" → Queued
	if _, err := reconcileRun(t, c, "run-identity-1"); err != nil {
		t.Fatalf("reconcile 1 (init) error: %v", err)
	}
	// Second reconcile: Queued → Admitted
	if _, err := reconcileRun(t, c, "run-identity-1"); err != nil {
		t.Fatalf("reconcile 2 (admit) error: %v", err)
	}
	// Third reconcile: Admitted → provision identity → Running
	if _, err := reconcileRun(t, c, "run-identity-1"); err != nil {
		t.Fatalf("reconcile 3 (provision) error: %v", err)
	}

	got := getRun(t, c, "run-identity-1")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseRunning {
		t.Fatalf("expected Running after identity provision, got %q", got.Status.Phase)
	}
	if got.Status.Identity.ServiceAccountName == "" {
		t.Error("Identity.ServiceAccountName must be set after provision")
	}
}

func TestReconcilerSandboxCreatedOnRunning(t *testing.T) {
	t.Parallel()
	sc := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
	run := newRun("run-sandbox-1")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)

	driveToRunning(t, r, "run-sandbox-1")

	// After driveToRunning, we're at Running. Now reconcile once more to trigger
	// the sandbox creation path in handleRunning.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "run-sandbox-1", Namespace: testNS},
	}); err != nil {
		t.Fatalf("reconcile (running) error: %v", err)
	}

	got := getRun(t, c, "run-sandbox-1")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseRunning {
		t.Fatalf("expected Running, got %q", got.Status.Phase)
	}
	if got.Status.Identity.SandboxName != k8sresources.RunName(run.UID) {
		t.Errorf("SandboxName = %q, want the run's sandbox %q", got.Status.Identity.SandboxName, k8sresources.RunName(run.UID))
	}
}

func TestReconcilerSandboxFailedTransitionsToFailed(t *testing.T) {
	t.Parallel()
	sc := &k8sresources.FakeSandboxClient{
		Status:   k8sresources.SandboxStatusFailed,
		ExitCode: 1,
	}
	run := newRun("run-sandbox-3")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)

	driveToRunning(t, r, "run-sandbox-3")
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "run-sandbox-3", Namespace: testNS},
	}); err != nil {
		t.Fatalf("reconcile (failed) error: %v", err)
	}

	got := getRun(t, c, "run-sandbox-3")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Fatalf("expected Failed, got %q", got.Status.Phase)
	}
	assertReadyMessage(t, c, "run-sandbox-3", "SandboxExitNonZero", "exited with code 1")
}

func TestReconcilerSandboxWithoutCompletionTransitionsToFailed(t *testing.T) {
	sc := &k8sresources.FakeSandboxClient{
		Status:        k8sresources.SandboxStatusFailed,
		CompletionErr: errors.New("agent container has not terminated"),
	}
	run := newRun("run-sandbox-no-exit")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)
	driveToRunning(t, r, run.Name)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: run.Name, Namespace: testNS}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	got := getRun(t, c, run.Name)
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	assertReadyMessage(t, c, run.Name, "SandboxExitUnavailable", "exit code")
}

func TestReconcilerSandboxAbsentTransitionsToFailed(t *testing.T) {
	t.Parallel()
	sc := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusAbsent}
	run := newRun("run-sandbox-4")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)

	driveToRunning(t, r, "run-sandbox-4")
	// First reconcile of Running: creates sandbox, gets Absent → transitions to Failed
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "run-sandbox-4", Namespace: testNS},
	}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	got := getRun(t, c, "run-sandbox-4")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseFailed {
		t.Fatalf("expected Failed on Absent sandbox, got %q", got.Status.Phase)
	}
	assertReadyMessage(t, c, "run-sandbox-4", "SandboxGone", "disappeared")
}

func TestReconcilerSandboxDeletedOnTerminal(t *testing.T) {
	t.Parallel()
	sc := &k8sresources.FakeSandboxClient{
		Status:   k8sresources.SandboxStatusSucceeded,
		ExitCode: 0,
	}
	run := newRun("run-sandbox-5")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)

	driveToRunning(t, r, "run-sandbox-5")
	// Reconcile: Running → Succeeded (Sandbox succeeded)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "run-sandbox-5", Namespace: testNS}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	// Reconcile: terminal handler revokes + deletes sandbox
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "run-sandbox-5", Namespace: testNS}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	got := getRun(t, c, "run-sandbox-5")
	if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseSucceeded || got.Status.Identity.SandboxName != "" || got.Status.Identity.ServiceAccountName != "" {
		t.Fatalf("terminal run status = phase %q identity %#v, want Succeeded with identity revoked", got.Status.Phase, got.Status.Identity)
	}
	// The ServiceAccount is revoked only after the sandbox is released.
	var sa corev1.ServiceAccount
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: k8sresources.AgentsNamespace, Name: k8sresources.RunName(run.UID)}, &sa); err == nil {
		t.Fatal("run ServiceAccount still exists after terminal release")
	}
	if want := []string{k8sresources.RunName(run.UID)}; !slices.Equal(sc.Deleted, want) {
		t.Fatalf("deleted sandboxes = %v, want %v", sc.Deleted, want)
	}
}

// A lost write of the sandbox name made every later reconcile re-check the
// existing Pod against the current runtime. Once those differed, the run
// could never record its sandbox and timed out although the Pod completed.
func TestReconcilerRecordsSandboxNameAfterStatusConflict(t *testing.T) {
	t.Parallel()

	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	run.Status.Identity.ServiceAccountName = "sproozi-run1"
	startedAt := metav1.NewTime(time.Now().Add(-time.Minute))
	run.Status.StartedAt = &startedAt
	live := newClientBuilder().
		WithObjects(append(fixtures(), run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()
	conflicts := 1
	c := interceptor.NewClient(live, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if r, ok := obj.(*sprooziv1alpha1.AgentRun); ok && r.Status.Identity.SandboxName != "" && conflicts > 0 {
				conflicts--
				// A concurrent writer changed the run since it was read.
				var latest sprooziv1alpha1.AgentRun
				if err := c.Get(ctx, client.ObjectKeyFromObject(r), &latest); err != nil {
					return err
				}
				latest.Annotations = map[string]string{"touched": "yes"}
				if err := c.Update(ctx, &latest); err != nil {
					return err
				}
				return apierrors.NewConflict(sprooziv1alpha1.GroupVersion.WithResource("agentruns").GroupResource(), r.Name, errors.New("modified"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	r := &controller.AgentRunReconciler{Client: c, APIReader: live, SandboxClient: &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusPending}}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: run.Name, Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	var got sprooziv1alpha1.AgentRun
	if err := live.Get(context.Background(), client.ObjectKeyFromObject(run), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Identity.SandboxName == "" || got.Annotations["touched"] != "yes" {
		t.Fatalf("sandbox name not recorded after a conflict: %+v", got.Status.Identity)
	}
}

// A reconcile whose cached run predates its own sandbox status write reads the
// run live instead of ensuring the existing Pod again.
func TestReconcilerStaleCacheDoesNotEnsureRecordedSandbox(t *testing.T) {
	t.Parallel()
	sc := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
	run := newRun("run-stale-sandbox")
	r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)
	driveToRunning(t, r, run.Name)
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: run.Name, Namespace: testNS}}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("reconcile (running) error: %v", err)
	}
	if len(sc.Ensured) != 1 {
		t.Fatalf("Ensured = %v, want one sandbox", sc.Ensured)
	}
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := w.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if stale, ok := obj.(*sprooziv1alpha1.AgentRun); ok {
				stale.Status.Identity.SandboxName = ""
			}
			return nil
		},
	})
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("reconcile (stale cache) error: %v", err)
	}
	if len(sc.Ensured) != 1 {
		t.Fatalf("Ensured = %v, want no second Ensure for a recorded sandbox", sc.Ensured)
	}
}

// A reconcile whose cached run predates a cancellation or a terminal phase
// never creates the sandbox Pod: it checks the run live first. An executor
// aborting a preparation relies on this, so that a run it has seen cancelled
// and ended never gains a Pod afterwards.
func TestReconcilerStaleCacheDoesNotCreateSandboxForEndedRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, test := range []struct {
		name string
		live func(client.Client, *sprooziv1alpha1.AgentRun) error
	}{
		{"cancelled", func(c client.Client, run *sprooziv1alpha1.AgentRun) error {
			run.Spec.Cancel = true
			return c.Update(ctx, run)
		}},
		{"terminal", func(c client.Client, run *sprooziv1alpha1.AgentRun) error {
			run.Status.Phase = sprooziv1alpha1.AgentRunPhaseCancelled
			return c.Status().Update(ctx, run)
		}},
		// The run's finalizer holds it with a deletion timestamp.
		{"deleted", func(c client.Client, run *sprooziv1alpha1.AgentRun) error { return c.Delete(ctx, run) }},
		{"replaced", func(c client.Client, run *sprooziv1alpha1.AgentRun) error {
			run.Finalizers = nil
			if err := c.Update(ctx, run); err != nil {
				return err
			}
			if err := c.Delete(ctx, run); err != nil {
				return err
			}
			replacement := newRun(run.Name)
			replacement.UID = "replacement-uid"
			return c.Create(ctx, replacement)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			sc := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
			run := newRun("run-ended-" + test.name)
			r, c := newReconcilerWithSandbox(sc, append(fixtures(), run)...)
			driveToRunning(t, r, run.Name)
			key := types.NamespacedName{Name: run.Name, Namespace: testNS}
			var stale sprooziv1alpha1.AgentRun
			if err := c.Get(context.Background(), key, &stale); err != nil {
				t.Fatal(err)
			}
			if err := test.live(c, stale.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if run, ok := obj.(*sprooziv1alpha1.AgentRun); ok && key.Name == stale.Name {
						stale.DeepCopyInto(run)
						return nil
					}
					return w.Get(ctx, key, obj, opts...)
				},
			})
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("reconcile (stale cache) error: %v", err)
			}
			if len(sc.Ensured) != 0 {
				t.Fatalf("Ensured = %v, want no sandbox for an ended run", sc.Ensured)
			}
		})
	}
}

// A managed run whose registration was cancelled before any run was bound to
// it ends Cancelled with reason SessionCancelled, not as a rejected binding.
func TestReconcilerUnboundCancelledManagedSessionEndsAsCancelled(t *testing.T) {
	t.Parallel()
	objs := fixtures()
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Annotations = map[string]string{registry.ManagedTemplateAnnotation: managedValue}
	run := newRun(runOne)
	c := newClientBuilder().
		WithObjects(append(objs, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID("registration-uid")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	store, err := registry.NewStore(c, testNS)
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.Create(context.Background(), registry.Registration{
		Harness: harness.NativeCodex, Principal: testPrincipal, SessionID: testSessionID, Epoch: 1, OperationID: testOperationID,
		InstructionDigest: registry.InstructionsDigest(tmpl.Spec.Instructions),
		OriginalDeadline:  time.Now().Add(time.Hour), TemplateName: tmpl.Name,
		Ceilings: map[sprooziv1alpha1.CapabilityKind]sprooziv1alpha1.EndpointBudget{
			sprooziv1alpha1.CapabilityKubernetesRead: {MaxUnits: 10}},
		NativeUUID: testNativeUUID, CheckpointDigest: strings.Repeat("b", 64), IntendedRunName: run.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Cancel(context.Background(), created.Reference); err != nil {
		t.Fatal(err)
	}
	sandbox := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
	r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: sandbox}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}
	for range 3 {
		if _, err := r.Reconcile(context.Background(), request); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseCancelled {
		t.Fatalf("phase = %q, want Cancelled", phase)
	}
	assertReadyMessage(t, c, runOne, "SessionCancelled", "cancelled")
	if len(sandbox.Ensured) != 0 {
		t.Fatalf("Ensured = %v, want no sandbox", sandbox.Ensured)
	}
}

// A managed run held in the queue past its session deadline must leave the
// queue as TimedOut. Before the fix it stayed Queued forever and kept a
// simulated admission slot ahead of later runs.
func TestReconcilerQueuedManagedRunPastDeadlineTimesOut(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Annotations = map[string]string{registry.ManagedTemplateAnnotation: managedValue}
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
	c := newClientBuilder().
		WithObjects(append(objs, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID("registration-uid")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	store, err := registry.NewStore(c, testNS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(context.Background(), registry.Registration{
		Harness: harness.NativeCodex, Principal: testPrincipal, SessionID: testSessionID, Epoch: 1, OperationID: testOperationID,
		InstructionDigest: registry.InstructionsDigest(tmpl.Spec.Instructions),
		OriginalDeadline:  time.Now().Add(time.Hour), TemplateName: tmpl.Name,
		Ceilings: map[sprooziv1alpha1.CapabilityKind]sprooziv1alpha1.EndpointBudget{
			sprooziv1alpha1.CapabilityKubernetesRead: {MaxUnits: 10}},
		NativeUUID: testNativeUUID, CheckpointDigest: strings.Repeat("b", 64), IntendedRunName: run.Name,
	}); err != nil {
		t.Fatalf("Create registration: %v", err)
	}
	expireRegistration(t, c, registry.NameForRun(run.Name))

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseTimedOut {
		t.Fatalf("phase = %q, want %q", phase, sprooziv1alpha1.AgentRunPhaseTimedOut)
	}
	assertReadyMessage(t, c, runOne, "SessionDeadlineExceeded", "deadline")
}

// expireRegistration moves a stored registration's deadline into the past,
// which the registry API itself refuses to create.
func expireRegistration(t *testing.T, c client.Client, name string) {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: name}, &cm); err != nil {
		t.Fatal(err)
	}
	for key, document := range cm.Data {
		var doc map[string]any
		if err := json.Unmarshal([]byte(document), &doc); err != nil {
			t.Fatal(err)
		}
		reg := doc["registration"].(map[string]any)
		reg["originalDeadline"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
		encoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cm.Data[key] = string(encoded)
	}
	if err := c.Update(context.Background(), &cm); err != nil {
		t.Fatal(err)
	}
}

// Input the agent contract refuses must fail the run before admission, so it
// never holds a slot under a cap while contract creation fails.
func TestReconcilerQueuedRunWithInvalidInputFailsBeforeAdmission(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*sprooziv1alpha1.AgentRun){
		"empty task": func(run *sprooziv1alpha1.AgentRun) { run.Spec.Task = "" },
		"duplicate capability": func(run *sprooziv1alpha1.AgentRun) {
			run.Spec.Capabilities = []sprooziv1alpha1.CapabilityKind{
				sprooziv1alpha1.CapabilityKubernetesRead, sprooziv1alpha1.CapabilityKubernetesRead}
		},
		"oversized event context": func(run *sprooziv1alpha1.AgentRun) {
			run.Spec.EventContext = map[string]string{"body": strings.Repeat("x", 17<<10)}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run := newRun(runOne)
			run.Status.Phase = sprooziv1alpha1.AgentRunPhaseQueued
			mutate(run)
			c := newClientBuilder().
				WithObjects(append(fixtures(), run)...).
				WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
				Build()

			if _, err := reconcileRun(t, c, runOne); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			got := getRun(t, c, runOne)
			if got.Status.Phase != sprooziv1alpha1.AgentRunPhaseFailed || got.Status.StartedAt != nil {
				t.Fatalf("phase = %q, startedAt = %v; want Failed without admission", got.Status.Phase, got.Status.StartedAt)
			}
			assertReadyMessage(t, c, runOne, "InvalidRunInput", "AgentTemplate sre-remediation", "AgentRuntime codex")
		})
	}
}

// Retention follows the policy a run was admitted under, not the policy its
// template names now.
func TestReconcilerRetentionUsesAdmittingPolicy(t *testing.T) {
	t.Parallel()

	objs := fixtures()
	short := objs[1].(*sprooziv1alpha1.AgentPolicy).DeepCopy()
	short.Name = "short-retention"
	short.Spec.RetentionTTL = metav1.Duration{Duration: time.Hour}
	objs[2].(*sprooziv1alpha1.AgentTemplate).Spec.PolicyRef.Name = short.Name
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseSucceeded
	run.Status.PolicyName = testPolicy // admitted under the 30-day policy
	finished := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	run.Status.CompletedAt = &finished
	c := newClientBuilder().
		WithObjects(append(objs, short, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		Build()

	if _, err := reconcileRun(t, c, runOne); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseSucceeded {
		t.Fatalf("phase = %q; the run was deleted under the template's new policy", phase)
	}
}

// A managed run whose session stop completed waits for its sandbox to finish,
// then ends Succeeded with SessionStopped, whatever the agent's exit code.
// Before, the stopped registration read as a binding conflict and the run was
// failed, and its sandbox released, while the executor was still capturing.
func TestReconcilerStoppedManagedSessionEndsAsStopped(t *testing.T) {
	t.Parallel()
	checkStoppedManagedSessionEnds(t, false)
}

// A stop that completed before the deadline must not read as a timeout when
// the controller first observes it afterwards, for example after downtime.
func TestReconcilerStoppedManagedSessionPastDeadlineEndsAsStopped(t *testing.T) {
	t.Parallel()
	checkStoppedManagedSessionEnds(t, true)
}

// A stop that completed needs no Pod built, so the managed-shape rules do not
// end it: a runtime edited into a wrong shape after its Pod was created still
// lets the run end Succeeded with SessionStopped. (The fixture runtime above
// has one container, so it lacks the managed shape too.)
func TestReconcilerStoppedManagedSessionIgnoresManagedShape(t *testing.T) {
	t.Parallel()
	checkStoppedManagedSessionEnds(t, false, func(rt *sprooziv1alpha1.AgentRuntime) {
		withManagedShape(rt)
		rt.Spec.PodTemplate.Spec.Containers[1].Env = []corev1.EnvVar{{Name: "LEAK", Value: "x"}}
	})
}

func checkStoppedManagedSessionEnds(t *testing.T, pastDeadline bool, shapes ...func(*sprooziv1alpha1.AgentRuntime)) {
	t.Helper()
	c := newStoppedManagedSession(t, pastDeadline, shapes...)
	sandbox := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning, ExitCode: 137}
	checkStoppedManagedSessionEndsWith(t, c, sandbox)
}

// newStoppedManagedSession returns a client holding a Running managed run
// whose session registration has stopped.
func newStoppedManagedSession(t *testing.T, pastDeadline bool, shapes ...func(*sprooziv1alpha1.AgentRuntime)) client.Client {
	t.Helper()
	objs := fixtures()
	for _, shape := range shapes {
		shape(objs[0].(*sprooziv1alpha1.AgentRuntime))
	}
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Annotations = map[string]string{registry.ManagedTemplateAnnotation: managedValue}
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	started := metav1.Now()
	run.Status.StartedAt = &started
	run.Status.PolicyName = testPolicy
	run.Status.Identity = sprooziv1alpha1.AgentRunIdentity{ServiceAccountName: "sa", SandboxName: "sandbox-run1"}
	controllerutil.AddFinalizer(run, "sproozi.com/agentrun-cleanup")
	c := newClientBuilder().
		WithObjects(append(objs, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID("registration-uid")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	store, err := registry.NewStore(c, testNS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(context.Background(), registry.Registration{
		Harness: harness.NativeCodex, Principal: testPrincipal, SessionID: testSessionID, Epoch: 1, OperationID: testOperationID,
		InstructionDigest: registry.InstructionsDigest(tmpl.Spec.Instructions),
		OriginalDeadline:  time.Now().Add(time.Hour), TemplateName: tmpl.Name,
		Ceilings: map[sprooziv1alpha1.CapabilityKind]sprooziv1alpha1.EndpointBudget{
			sprooziv1alpha1.CapabilityKubernetesRead: {MaxUnits: 10}},
		NativeUUID: testNativeUUID, CheckpointDigest: strings.Repeat("b", 64), IntendedRunName: run.Name,
	}); err != nil {
		t.Fatal(err)
	}
	editRegistration(t, c, registry.NameForRun(run.Name), func(doc map[string]any) {
		doc["phase"] = "stopped"
		doc["runUid"] = string(run.UID)
		doc["podUid"] = "pod-uid-1"
		doc["receipt"] = map[string]any{"checkpointDigest": strings.Repeat("c", 64),
			"seals": map[string]any{"kubernetes.read": map[string]any{"Units": 1, "CostMicros": 0}}}
		if pastDeadline {
			registration, _ := doc["registration"].(map[string]any)
			registration["originalDeadline"] = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
		}
	})
	return c
}

func checkStoppedManagedSessionEndsWith(t *testing.T, c client.Client, sandbox *k8sresources.FakeSandboxClient) {
	t.Helper()
	r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: sandbox}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}
	reconcile()
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseRunning {
		ready := apimeta.FindStatusCondition(getRun(t, c, runOne).Status.Conditions, "Ready")
		t.Fatalf("phase while capture runs = %q (%+v), want Running", phase, ready)
	}
	if len(sandbox.Deleted) != 0 {
		t.Fatal("sandbox released while the executor was still capturing")
	}
	sandbox.Status = k8sresources.SandboxStatusFailed
	reconcile()
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded", phase)
	}
	assertReadyMessage(t, c, runOne, "SessionStopped", "session stopped")
}

// An abort cancels the registration before it sets spec.cancel on the run. A
// reconcile in between must end the run Cancelled, not Failed with
// SessionBindingRejected.
func TestReconcilerCancelledManagedSessionEndsAsCancelled(t *testing.T) {
	t.Parallel()
	objs := fixtures()
	tmpl := objs[2].(*sprooziv1alpha1.AgentTemplate)
	tmpl.Annotations = map[string]string{registry.ManagedTemplateAnnotation: managedValue}
	run := newRun(runOne)
	run.Status.Phase = sprooziv1alpha1.AgentRunPhaseRunning
	started := metav1.Now()
	run.Status.StartedAt = &started
	run.Status.PolicyName = testPolicy
	run.Status.Identity = sprooziv1alpha1.AgentRunIdentity{ServiceAccountName: "sa", SandboxName: "sandbox-run1"}
	controllerutil.AddFinalizer(run, "sproozi.com/agentrun-cleanup")
	c := newClientBuilder().
		WithObjects(append(objs, run)...).
		WithStatusSubresource(&sprooziv1alpha1.AgentRun{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID("registration-uid")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	store, err := registry.NewStore(c, testNS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(context.Background(), registry.Registration{
		Harness: harness.NativeCodex, Principal: testPrincipal, SessionID: testSessionID, Epoch: 1, OperationID: testOperationID,
		InstructionDigest: registry.InstructionsDigest(tmpl.Spec.Instructions),
		OriginalDeadline:  time.Now().Add(time.Hour), TemplateName: tmpl.Name,
		Ceilings: map[sprooziv1alpha1.CapabilityKind]sprooziv1alpha1.EndpointBudget{
			sprooziv1alpha1.CapabilityKubernetesRead: {MaxUnits: 10}},
		NativeUUID: testNativeUUID, CheckpointDigest: strings.Repeat("b", 64), IntendedRunName: run.Name,
	}); err != nil {
		t.Fatal(err)
	}
	editRegistration(t, c, registry.NameForRun(run.Name), func(doc map[string]any) {
		doc["phase"] = "cancelled"
		doc["runUid"] = string(run.UID)
	})

	sandbox := &k8sresources.FakeSandboxClient{Status: k8sresources.SandboxStatusRunning}
	r := &controller.AgentRunReconciler{Client: c, APIReader: c, SandboxClient: sandbox}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: runOne, Namespace: testNS}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if phase := getPhase(t, c, runOne); phase != sprooziv1alpha1.AgentRunPhaseCancelled {
		t.Fatalf("phase = %q, want Cancelled", phase)
	}
	assertReadyMessage(t, c, runOne, "SessionCancelled", "cancelled")
}

// editRegistration rewrites a stored registration document.
func editRegistration(t *testing.T, c client.Client, name string, edit func(map[string]any)) {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: name}, &cm); err != nil {
		t.Fatal(err)
	}
	for key, document := range cm.Data {
		var doc map[string]any
		if err := json.Unmarshal([]byte(document), &doc); err != nil {
			t.Fatal(err)
		}
		edit(doc)
		encoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cm.Data[key] = string(encoded)
	}
	if err := c.Update(context.Background(), &cm); err != nil {
		t.Fatal(err)
	}
}
