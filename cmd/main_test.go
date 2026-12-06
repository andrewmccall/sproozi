package main

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

func TestControllerReadsConfigMapsWithoutClusterWideInformer(t *testing.T) {
	options := controllerClientOptions()
	if options.Cache != nil {
		for _, object := range options.Cache.DisableFor {
			if _, ok := object.(*corev1.ConfigMap); ok {
				return
			}
		}
	}
	t.Fatal("ConfigMap reads would start a cluster-wide informer despite namespace-only get/create/delete RBAC")
}

// The controller's RBAC lets it list and watch sandbox objects only in
// sproozi-agents (config/agent-rbac). An informer for any of them that lists
// every namespace never syncs: the Pod watch stops the manager at startup, and
// a cached ServiceAccount or NetworkPolicy read blocks its reconcile.
func TestControllerCachesSandboxObjectsOnlyInAgentsNamespace(t *testing.T) {
	options := controllerCacheOptions()
	scoped := make(map[string][]string)
	for object, byObject := range options.ByObject {
		scoped[fmt.Sprintf("%T", object)] = slices.Sorted(maps.Keys(byObject.Namespaces))
	}
	want := []string{k8sresources.AgentsNamespace}
	for _, object := range []any{&corev1.Pod{}, &corev1.ServiceAccount{}, &networkingv1.NetworkPolicy{}} {
		kind := fmt.Sprintf("%T", object)
		if got := scoped[kind]; !slices.Equal(got, want) {
			t.Errorf("%s informer lists namespaces %v (none: every namespace); want only %v", kind, got, want)
		}
	}
	if len(options.DefaultNamespaces) != 0 {
		t.Errorf("DefaultNamespaces %v would also scope the AgentRun, policy, template and runtime watches",
			slices.Sorted(maps.Keys(options.DefaultNamespaces)))
	}
}
