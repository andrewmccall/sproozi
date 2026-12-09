package manifests_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	agentsNamespace = "sproozi-agents"
	verbGet         = "get"
)

func TestAgentRBACBootstrapsNamespaceAndBindsController(t *testing.T) {
	docs := renderKustomization(t, filepath.Join(repoRoot(t), "config", "agent-rbac"))
	var namespace, controllerBinding bool
	for _, doc := range docs {
		if doc[keyKind] == "Namespace" && metadataName(doc) == agentsNamespace {
			namespace = true
		}
		if doc[keyKind] != kindRoleBinding {
			continue
		}
		subjects, _ := doc["subjects"].([]any)
		for _, raw := range subjects {
			subject, _ := raw.(map[string]any)
			controllerBinding = controllerBinding || (subject[keyKind] == rbacv1.ServiceAccountKind &&
				subject["name"] == controllerManagerName && subject["namespace"] == systemNamespace)
		}
	}
	if !namespace || !controllerBinding {
		t.Fatalf("sandbox RBAC cannot bootstrap its namespace or bind the controller: namespace=%t binding=%t",
			namespace, controllerBinding)
	}
}

func decodeRules(t *testing.T, doc map[string]any) []rbacv1.PolicyRule {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := json.Unmarshal(data, &role); err != nil {
		t.Fatal(err)
	}
	return role.Rules
}
