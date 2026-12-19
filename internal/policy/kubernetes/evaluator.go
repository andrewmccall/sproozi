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

// Package kubernetes provides pure Kubernetes AgentRun admission evaluation.
package kubernetes

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/mcppolicy"
	packagepolicy "github.com/andrewmccall/sproozi/internal/packages"
)

// DenialReason is a stable, non-sensitive typed reason for an admission denial.
type DenialReason string

const (
	// DenialCapabilityNotAllowed means the run requests a capability the policy does not permit.
	DenialCapabilityNotAllowed DenialReason = "CapabilityNotAllowed"
	// DenialEgressProfileNotAllowed means the template selects an egress profile the policy does not permit.
	DenialEgressProfileNotAllowed DenialReason = "EgressProfileNotAllowed"
	// DenialResourceLimitExceeded means the runtime resource limit exceeds the policy bound.
	DenialResourceLimitExceeded DenialReason = "ResourceLimitExceeded"
	DenialPackageScopeInvalid   DenialReason = "PackageScopeInvalid"
	DenialMCPScopeInvalid       DenialReason = "MCPScopeInvalid"
	// DenialGitHubScopeInvalid means the run requests github.pull_request and the policy names no repository.
	DenialGitHubScopeInvalid DenialReason = "GitHubScopeInvalid"
	// DenialEgressScopeInvalid means the run requests network.egress and its template selects no egress profile.
	DenialEgressScopeInvalid DenialReason = "EgressScopeInvalid"
)

// Denial carries the reason and a non-sensitive explanation for an admission denial.
type Denial struct {
	// Reason is the stable typed reason.
	Reason DenialReason
	// Message is a non-sensitive string safe to surface in status conditions.
	Message string
}

// Evaluate returns a non-nil Denial if the run, template, or runtime violates
// the policy, or nil if the run is permitted. All inputs are treated as read-only.
//
// Checks performed (in order):
//  1. Requested capabilities ⊆ AllowedCapabilities; each requested MCP
//     capability has a valid tool scope and no monetary budget
//  2. A requested packages.install capability has a valid package scope
//  3. Template egress profiles ⊆ policy EgressProfiles
//  4. Combined runtime container limits ≤ policy ResourceBounds.Max (fails
//     closed: a missing limit for a policy-bounded resource is denied)
//  5. Runtime EphemeralWorkspace.SizeLimit ≤ ResourceBounds.Max[ephemeral-storage]
//
// Namespace, repository and MCP tool scoping are enforced per request by the
// gateway, not here, because AgentRun and AgentTemplate do not carry
// target-namespace or repository fields.
func Evaluate(
	pol sprooziv1alpha1.AgentPolicySpec,
	tmpl sprooziv1alpha1.AgentTemplateSpec,
	run sprooziv1alpha1.AgentRunSpec,
	rt sprooziv1alpha1.AgentRuntimeSpec,
) *Denial {
	allowed := make(map[sprooziv1alpha1.CapabilityKind]struct{}, len(pol.AllowedCapabilities))
	for _, c := range pol.AllowedCapabilities {
		allowed[c] = struct{}{}
	}
	for _, c := range run.Capabilities {
		if _, ok := allowed[c]; !ok {
			return &Denial{
				Reason:  DenialCapabilityNotAllowed,
				Message: fmt.Sprintf("capability %q is not permitted by the policy", c),
			}
		}
		if name, mcp := c.MCPServerName(); mcp {
			if _, scoped := pol.MCPServers[name]; !scoped {
				return &Denial{Reason: DenialMCPScopeInvalid, Message: fmt.Sprintf(
					"capability %q has no tool scope; add mcpServers.%s.tools to the policy", c, name)}
			}
			if _, err := mcppolicy.CompileScope(pol.MCPServers[name]); err != nil {
				return &Denial{Reason: DenialMCPScopeInvalid, Message: fmt.Sprintf(
					"MCP tool scope mcpServers.%s is invalid: %v", name, err)}
			}
			if limits := pol.Budgets[c]; limits.MaxCostMicros > 0 {
				return &Denial{Reason: DenialMCPScopeInvalid, Message: "MCP capabilities have no trusted monetary pricing"}
			}
		}
	}
	if hasCapability(run.Capabilities, sprooziv1alpha1.CapabilityPackagesInstall) {
		if err := packagepolicy.ValidateScope(pol.PackagesInstall); err != nil {
			return &Denial{Reason: DenialPackageScopeInvalid, Message: fmt.Sprintf(
				"packagesInstall in the policy is invalid: %v", err)}
		}
	}

	permittedProfiles := make(map[string]struct{}, len(pol.EgressProfiles))
	for _, p := range pol.EgressProfiles {
		permittedProfiles[p] = struct{}{}
	}
	for _, p := range tmpl.EgressProfiles {
		if _, ok := permittedProfiles[p]; !ok {
			return &Denial{
				Reason:  DenialEgressProfileNotAllowed,
				Message: fmt.Sprintf("egress profile %q is not permitted by the policy", p),
			}
		}
	}

	// Authorize the exact container limits that provisioning copies. Every
	// container, including administrator sidecars, consumes the Pod budget.
	for resourceName, maxQty := range pol.ResourceBounds.Max {
		total := resource.Quantity{}
		if len(rt.PodTemplate.Spec.Containers) == 0 {
			return &Denial{Reason: DenialResourceLimitExceeded, Message: "runtime has no containers"}
		}
		for _, container := range rt.PodTemplate.Spec.Containers {
			limit, ok := container.Resources.Limits[resourceName]
			if !ok || limit.Sign() <= 0 {
				return &Denial{Reason: DenialResourceLimitExceeded, Message: fmt.Sprintf("container %q has no positive limit for %q", container.Name, resourceName)}
			}
			total.Add(limit)
		}
		if total.Cmp(maxQty) > 0 {
			return &Denial{Reason: DenialResourceLimitExceeded, Message: fmt.Sprintf("combined container %q limit %s exceeds policy bound %s", resourceName, total.String(), maxQty.String())}
		}
	}

	// Check EphemeralWorkspace.SizeLimit against the ephemeral-storage bound (PRD §5
	// "storage limits"). An unset SizeLimit is treated as zero (no ephemeral workspace
	// configured), which is always within any finite bound.
	if maxEphemeral, ok := pol.ResourceBounds.Max[corev1.ResourceEphemeralStorage]; ok {
		wsSize := rt.EphemeralWorkspace.SizeLimit
		if !wsSize.IsZero() && wsSize.Cmp(maxEphemeral) > 0 {
			return &Denial{
				Reason:  DenialResourceLimitExceeded,
				Message: fmt.Sprintf("runtime ephemeral workspace size %s exceeds policy bound %s", wsSize.String(), maxEphemeral.String()),
			}
		}
	}

	return nil
}

// EvaluateNew applies Evaluate and then refuses a run that requests a
// capability whose scope is empty, so that the gateway could never serve a
// request for it: github.pull_request with no repository in the policy, or
// network.egress with no egress profile in the template.
//
// It is only for a run not yet admitted. An active run with such a scope was
// admitted before this rule or before an edit emptied the scope; its other
// capabilities work, so Evaluate leaves it running and the gateway refuses the
// requests it cannot serve.
func EvaluateNew(
	pol sprooziv1alpha1.AgentPolicySpec,
	tmpl sprooziv1alpha1.AgentTemplateSpec,
	run sprooziv1alpha1.AgentRunSpec,
	rt sprooziv1alpha1.AgentRuntimeSpec,
) *Denial {
	if denial := Evaluate(pol, tmpl, run, rt); denial != nil {
		return denial
	}
	if hasCapability(run.Capabilities, sprooziv1alpha1.CapabilityGitHubPullRequest) && len(pol.GitHubPullRequest.Repositories) == 0 {
		return &Denial{Reason: DenialGitHubScopeInvalid, Message: `capability "github.pull_request" has no repository; ` +
			"add one to githubPullRequest.repositories in the policy, or do not request the capability"}
	}
	// Evaluate has checked that the policy permits every profile selected here.
	if hasCapability(run.Capabilities, sprooziv1alpha1.CapabilityNetworkEgress) && len(tmpl.EgressProfiles) == 0 {
		return &Denial{Reason: DenialEgressScopeInvalid, Message: `capability "network.egress" has no egress profile; ` +
			"add one that the policy's egressProfiles permits to egressProfiles in the template, or do not request the capability"}
	}
	return nil
}

func hasCapability(caps []sprooziv1alpha1.CapabilityKind, want sprooziv1alpha1.CapabilityKind) bool {
	return slices.Contains(caps, want)
}
