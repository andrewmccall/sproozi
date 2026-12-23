package kubernetes_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/gateway"
	gatewaykube "github.com/andrewmccall/sproozi/internal/gateway/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const fixtureExecutionUID = "run-uid"

type managedFixture struct {
	kube     client.Client
	finder   *gatewaykube.Authenticator
	subject  gatewaykube.ServiceAccountIdentity
	store    *registry.Store
	ref      registry.Reference
	run      *api.AgentRun
	template *api.AgentTemplate
	policy   *api.AgentPolicy
	pod      *corev1.Pod
}

func managedExecution(t *testing.T, register bool) *managedFixture {
	t.Helper()
	return managedExecutionUnder(t, register, api.CapabilityModelInference, api.EndpointBudget{MaxUnits: 2})
}

// managedExecutionUnder is managedExecution granted cap alone, registered with
// ceiling.
func managedExecutionUnder(t *testing.T, register bool, cap api.CapabilityKind, ceiling api.EndpointBudget) *managedFixture {
	t.Helper()
	f := &managedFixture{
		subject:  gatewaykube.ServiceAccountIdentity{Namespace: testAgentsNamespace, Name: testRunServiceAccount, UID: "sa-uid", PodName: "worker", PodUID: "pod-uid"},
		run:      &api.AgentRun{ObjectMeta: metav1.ObjectMeta{Name: "visit-1", Namespace: testNamespace, UID: fixtureExecutionUID}, Spec: api.AgentRunSpec{TemplateRef: api.AgentTemplateReference{Name: testTemplateName}, Capabilities: []api.CapabilityKind{cap}}, Status: api.AgentRunStatus{Phase: api.AgentRunPhaseRunning, StartedAt: &metav1.Time{Time: time.Now()}, Identity: api.AgentRunIdentity{ServiceAccountName: testRunServiceAccount, SandboxName: "worker"}}},
		template: &api.AgentTemplate{ObjectMeta: metav1.ObjectMeta{Name: testTemplateName, Namespace: testNamespace, UID: "template-uid", Annotations: map[string]string{registry.ManagedTemplateAnnotation: "true"}}, Spec: api.AgentTemplateSpec{PolicyRef: api.AgentPolicyReference{Name: testPolicyName}, Instructions: "trusted instructions"}},
		policy:   &api.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Name: testPolicyName, Namespace: testNamespace, UID: "policy-uid", Generation: 1}, Spec: api.AgentPolicySpec{MaxExecutionDuration: metav1.Duration{Duration: time.Hour}, AllowedCapabilities: []api.CapabilityKind{cap}, Budgets: map[api.CapabilityKind]api.EndpointBudget{cap: {MaxUnits: 100}}}},
		pod:      &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: testAgentsNamespace, UID: "pod-uid", Labels: map[string]string{testRunUIDLabel: fixtureExecutionUID}}, Spec: corev1.PodSpec{ServiceAccountName: testRunServiceAccount}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "agent", ContainerID: "container://native", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}},
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: f.subject.Name, Namespace: f.subject.Namespace, UID: types.UID(f.subject.UID), Labels: map[string]string{testManagedByLabel: testManagedByValue, testRunLabel: f.run.Name, testRunNamespaceLabel: f.run.Namespace, testRunUIDLabel: string(f.run.UID)}}}
	f.kube = fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(&api.AgentRun{}).WithObjects(f.run, f.template, f.policy, f.pod, sa).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if obj.GetUID() == "" {
			obj.SetUID("registry-uid")
		}
		return c.Create(ctx, obj, opts...)
	}}).Build()
	f.finder = gatewaykube.NewAuthenticator(nil, "", f.kube, testAgentsNamespace)
	var err error
	f.store, err = registry.NewStore(f.kube, testNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if register {
		record, err := f.store.Create(t.Context(), registry.Registration{Harness: harness.NativeCodex, Principal: "operator", SessionID: "session-1", Epoch: 1, OperationID: "move-1", NativeUUID: "12345678-1234-1234-1234-123456789abc", InstructionDigest: registry.InstructionsDigest(f.template.Spec.Instructions), OriginalDeadline: time.Now().Add(time.Hour), TemplateName: f.template.Name, Ceilings: map[api.CapabilityKind]api.EndpointBudget{cap: ceiling}, CheckpointDigest: strings.Repeat("b", 64), IntendedRunName: f.run.Name})
		if err != nil {
			t.Fatal(err)
		}
		f.ref = record.Reference
		if _, err = f.store.BindRun(t.Context(), f.ref, string(f.run.UID)); err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.Prepared(t.Context(), f.ref, string(f.pod.UID)); err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.Activate(t.Context(), f.ref); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestManagedRunFinderResolvesConcreteExecutionAllocation(t *testing.T) {
	f := managedExecution(t, true)
	grant, err := f.finder.Find(t.Context(), f.subject)
	if err != nil {
		t.Fatal(err)
	}
	a := grant.Allocations[api.CapabilityModelInference]
	if !grant.Managed || grant.Execution.Backend != gateway.BackendKubernetes || grant.Execution.UID != fixtureExecutionUID || a.AccountKey != "run-uid/model.inference" || a.Ceiling.MaxUnits != 2 {
		t.Fatalf("resolved grant: %+v allocation: %+v", grant, a)
	}
	if err := f.finder.Revalidate(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Stop(t.Context(), f.ref); err != nil {
		t.Fatal(err)
	}
	if err := f.finder.Revalidate(t.Context(), grant); !errors.Is(err, gateway.ErrGrantRevoked) {
		t.Fatalf("stopping native worker retained authority: %v", err)
	}
}

// A session registered with no limit for a capability is granted none, until
// the policy sets one: that limit then binds its next call. A session with a
// limit keeps it whatever the policy says (ADR 0051).
func TestManagedRunWithoutALimitTakesOnlyThePolicys(t *testing.T) {
	limited := api.EndpointBudget{MaxUnits: 100, MaxCostMicros: 7}
	for name, test := range map[string]struct{ ceiling, policy, want api.EndpointBudget }{
		"neither has a limit": {},
		"policy limit":        {policy: limited, want: limited},
		"session limit":       {ceiling: limited, want: limited},
		"both, policy looser": {ceiling: api.EndpointBudget{MaxUnits: 2}, policy: limited, want: api.EndpointBudget{MaxUnits: 2, MaxCostMicros: 7}},
	} {
		for _, capability := range []api.CapabilityKind{api.CapabilityModelInference, api.CapabilityKubernetesRead,
			api.CapabilityGitHubPullRequest, api.CapabilityNetworkEgress, api.CapabilityPackagesInstall, "mcp.docs"} {
			t.Run(name+" "+string(capability), func(t *testing.T) {
				f := managedExecutionUnder(t, true, capability, test.ceiling)
				f.policy.Spec.Budgets = nil
				if test.policy != (api.EndpointBudget{}) {
					f.policy.Spec.Budgets = map[api.CapabilityKind]api.EndpointBudget{capability: test.policy}
				}
				if err := f.kube.Update(t.Context(), f.policy); err != nil {
					t.Fatal(err)
				}
				grant, err := f.finder.Find(t.Context(), f.subject)
				if err != nil {
					t.Fatal(err)
				}
				limits, configured, err := grant.BudgetLimits(capability)
				if err != nil || !configured || limits != test.want {
					t.Fatalf("limits %+v, configured %v, %v; want %+v", limits, configured, err, test.want)
				}
				if _, _, err = grant.BudgetLimits("mcp.absent"); !errors.Is(err, gateway.ErrRefusedBudget) {
					t.Fatalf("a capability the registration does not grant: %v, want refused", err)
				}
			})
		}
	}
}

// A grant answers that it has no limit only for an allocation that says so.
// One that is absent, has no account, is used up or states a negative limit
// is refused, as is a negative limit in the policy (ADR 0051).
func TestManagedGrantReadsNoOtherZeroAsNoLimit(t *testing.T) {
	const docs = api.CapabilityKind("mcp.docs")
	for name, test := range map[string]struct {
		allocations map[api.CapabilityKind]gateway.Allocation
		policy      api.EndpointBudget
		refused     bool
	}{
		"no limit":        {allocations: map[api.CapabilityKind]gateway.Allocation{docs: {AccountKey: "a"}}},
		"absent":          {refused: true},
		"no account":      {allocations: map[api.CapabilityKind]gateway.Allocation{docs: {}}, refused: true},
		"used up":         {allocations: map[api.CapabilityKind]gateway.Allocation{docs: {AccountKey: "a", Exhausted: true}}, refused: true},
		"negative":        {allocations: map[api.CapabilityKind]gateway.Allocation{docs: {AccountKey: "a", Ceiling: api.EndpointBudget{MaxUnits: -1}}}, refused: true},
		"negative policy": {allocations: map[api.CapabilityKind]gateway.Allocation{docs: {AccountKey: "a"}}, policy: api.EndpointBudget{MaxUnits: -1}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := gateway.ExecutionGrant{Managed: true, Allocations: test.allocations}
			g.Policy.Spec.Budgets = map[api.CapabilityKind]api.EndpointBudget{docs: test.policy}
			limits, _, err := g.BudgetLimits(docs)
			if errors.Is(err, gateway.ErrRefusedBudget) != test.refused || err == nil && limits != (api.EndpointBudget{}) {
				t.Fatalf("limits %+v, %v; want refused %v", limits, err, test.refused)
			}
		})
	}
}

func TestManagedRunFinderDeniesMissingRegistration(t *testing.T) {
	f := managedExecution(t, false)
	if grant, err := f.finder.Find(t.Context(), f.subject); err == nil || grant != nil {
		t.Fatalf("unregistered managed template authenticated: %+v %v", grant, err)
	}
}

func TestManagedRunFinderRevalidatesNativeWorkerAndTrustedInstructions(t *testing.T) {
	for _, name := range []string{"changed pod UID", "terminated native container", "changed instructions", "changed policy", "ordinary expired deadline"} {
		t.Run(name, func(t *testing.T) {
			f := managedExecution(t, true)
			grant, err := f.finder.Find(t.Context(), f.subject)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "changed pod UID":
				f.pod.UID = "replacement-pod"
				err = f.kube.Update(t.Context(), f.pod)
			case "terminated native container":
				f.pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
				err = f.kube.Status().Update(t.Context(), f.pod)
			case "changed instructions":
				f.template.Spec.Instructions = "revised instructions"
				err = f.kube.Update(t.Context(), f.template)
			case "changed policy":
				f.policy.Generation++
				f.policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 1}
				err = f.kube.Update(t.Context(), f.policy)
			case "ordinary expired deadline":
				delete(f.template.Annotations, registry.ManagedTemplateAnnotation)
				err = f.kube.Update(t.Context(), f.template)
				if err == nil {
					f.run.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
					err = f.kube.Status().Update(t.Context(), f.run)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := f.finder.Revalidate(t.Context(), grant); !errors.Is(err, gateway.ErrGrantRevoked) {
				t.Fatalf("changed native ownership retained grant: %v", err)
			}
		})
	}
}

// The controller may keep an expired session's sandbox while its work is
// saved (ADR 0100). Everything else about the run is still live then: it is
// Running, its registration active and its agent container running. The
// deadline alone refuses a new request and a session already open.
func TestExpiredManagedRunIsRefusedWhileItsWorkIsSaved(t *testing.T) {
	f := managedExecution(t, true)
	grant, err := f.finder.Find(t.Context(), f.subject)
	if err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: testNamespace, Name: registry.NameForRun(f.run.Name)}
	if err = f.kube.Get(t.Context(), key, &cm); err != nil {
		t.Fatal(err)
	}
	for name, document := range cm.Data {
		var doc map[string]any
		if err = json.Unmarshal([]byte(document), &doc); err != nil {
			t.Fatal(err)
		}
		doc["registration"].(map[string]any)["originalDeadline"] = time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cm.Data[name] = string(data)
	}
	if err = f.kube.Update(t.Context(), &cm); err != nil {
		t.Fatal(err)
	}
	if _, err = f.finder.Find(t.Context(), f.subject); !errors.Is(err, registry.ErrExpired) {
		t.Fatalf("expired session got a grant: %v", err)
	}
	if err = f.finder.Revalidate(t.Context(), grant); err == nil {
		t.Fatal("an open gateway session outlived its deadline")
	}
}
