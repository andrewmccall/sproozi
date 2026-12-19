package manifests_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	sigyaml "sigs.k8s.io/yaml"
)

// controllerGrants resolves every rule bound to the controller's
// ServiceAccount in the release install: config/install and config/agent-rbac.
func controllerGrants(t *testing.T) []grant {
	t.Helper()
	docs := append(renderInstall(t), renderKustomization(t, filepath.Join(repoRoot(t), "config", "agent-rbac"))...)
	return grantsFor(t, docs, systemNamespace, controllerManagerName)
}

// TestInstalledControllerRoleCoversGeneratedRole guards the AGENTS.md rule that
// a +kubebuilder:rbac marker change must also reach the hand-maintained roles
// the controller runs with: config/rbac/role.yaml is generated and not
// installed. A marker with namespace= generates a Role in that namespace.
func TestInstalledControllerRoleCoversGeneratedRole(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	installed := controllerGrants(t)
	var rules int
	for doc := range bytes.SplitSeq(data, []byte("\n---\n")) {
		var generated rbacv1.Role // a ClusterRole decodes the same, with no namespace
		if err := sigyaml.Unmarshal(doc, &generated); err != nil {
			t.Fatal(err)
		}
		rules += len(generated.Rules)
		for _, rule := range generated.Rules {
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					for _, verb := range rule.Verbs {
						if !allows(installed, generated.Namespace, group, resource, verb) {
							t.Errorf("generated %s %s grants %s but the installed controller roles do not;"+
								" change config/rbac/controller_manager_role.yaml or config/agent-rbac/controller_sandbox_role.yaml too",
								generated.Kind, generated.Name, controllerGrant{generated.Namespace, group, resource, verb})
						}
					}
				}
			}
		}
	}
	if rules == 0 {
		t.Fatal("generated config/rbac/role.yaml has no rules")
	}
}

// controllerGrant is one verb the controller holds on one resource, in one
// namespace ("" is every namespace).
type controllerGrant struct{ namespace, group, resource, verb string }

func (g controllerGrant) String() string {
	where := "in every namespace"
	if g.namespace != "" {
		where = "in " + g.namespace
	}
	resource := g.resource
	if g.group != "" {
		resource += "." + g.group
	}
	return g.verb + " " + resource + " " + where
}

// controllerNeeds is every grant a code path of the controller binary uses,
// and nothing else. Wider access is a rule to remove, not a line to add here.
func controllerNeeds() map[controllerGrant]bool {
	needs := make(map[controllerGrant]bool)
	add := func(namespace, group string, resources, verbs []string) {
		for _, resource := range resources {
			for _, verb := range verbs {
				needs[controllerGrant{namespace, group, resource, verb}] = true
			}
		}
	}
	const watch = "watch"
	informer := []string{verbGet, verbList, watch}
	// AgentRuns in every namespace: the For watch and its cache, the cleanup
	// finalizer (an Update of the run itself), retention (Delete) and status
	// writes. The controller's client issues no patches, and it sets no owner
	// references, so it needs no agentruns/finalizers.
	add("", groupSproozi, []string{resourceAgentRuns}, append(informer, verbUpdate, verbDelete))
	add("", groupSproozi, []string{"agentruns/status"}, []string{verbUpdate})
	// The template, policy and runtime watches.
	add("", groupSproozi, []string{"agentpolicies", "agentruntimes", "agenttemplates"}, informer)
	// A managed run's session registration and profile archive, in the run's
	// namespace, read uncached (cmd/main.go disables the ConfigMap cache).
	add("", "", []string{resourceConfigMaps}, []string{verbGet})
	// Leader election: the Lease lock gets, creates and renews one Lease, and
	// the recorder creates and patches events about it. Nothing else in
	// sproozi-system, where the gateway's configuration ConfigMaps live.
	add(systemNamespace, "coordination.k8s.io", []string{"leases"}, []string{verbGet, verbCreate, verbUpdate})
	add(systemNamespace, "", []string{"events"}, []string{verbCreate, verbPatch})
	// Sandbox objects, only in sproozi-agents. The Pod watch and the cached
	// ServiceAccount and NetworkPolicy reads run informers that cmd/main.go
	// scopes to that namespace.
	add(agentsNamespace, "", []string{resourcePods, "serviceaccounts"}, append(informer, verbCreate, verbDelete))
	// A run's NetworkPolicy is reconciled in place when its policy changes.
	add(agentsNamespace, "networking.k8s.io", []string{"networkpolicies"},
		append(informer, verbCreate, verbUpdate, verbDelete))
	// Contracts, and the trust bundles a Pod mounts, read uncached.
	add(agentsNamespace, "", []string{resourceConfigMaps}, []string{verbGet, verbCreate, verbDelete})
	// A named login's claim is created on first use and outlives every run. It
	// is read, uncached and by name, only when its create is refused.
	add(agentsNamespace, "", []string{"persistentvolumeclaims"}, []string{verbGet, verbCreate})
	return needs
}

// TestControllerGrantsAreExactlyWhatItsCodeNeeds fails on any grant to the
// controller beyond controllerNeeds, naming it, and on any need the installed
// rules do not grant.
func TestControllerGrantsAreExactlyWhatItsCodeNeeds(t *testing.T) {
	needs := controllerNeeds()
	grants := controllerGrants(t)
	for _, g := range grants {
		for _, group := range g.apiGroups {
			for _, resource := range g.resources {
				for _, verb := range g.verbs {
					got := controllerGrant{g.namespace, group, resource, verb}
					if len(g.resourceNames) > 0 {
						t.Errorf("controller grant %s is limited to %v, which this test does not model", got, g.resourceNames)
					}
					if !needs[got] {
						t.Errorf("controller can %s, which no code path needs; remove the rule", got)
					}
				}
			}
		}
	}
	for need := range needs {
		if !allows(grants, need.namespace, need.group, need.resource, need.verb) {
			t.Errorf("controller cannot %s, which its code needs", need)
		}
	}
}
