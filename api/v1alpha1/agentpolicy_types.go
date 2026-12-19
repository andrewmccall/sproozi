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

package v1alpha1

import (
	"strings"

	"github.com/andrewmccall/sproozi/internal/nativeconfig"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
)

// AgentPolicySpec defines the live authorization policy for AgentRuns.
type AgentPolicySpec struct {
	// AllowedCapabilities lists the capabilities that a run may request.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:MinItems=1
	AllowedCapabilities []CapabilityKind `json:"allowedCapabilities"`

	// MCPServers constrains named MCP capabilities. Registration URLs and
	// provider credentials belong exclusively to trusted gateway configuration.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'))",message="MCP server names must be DNS labels"
	MCPServers map[string]MCPServerScope `json:"mcpServers,omitempty"`

	// KubernetesRead constrains Kubernetes read operations.
	KubernetesRead KubernetesReadScope `json:"kubernetesRead"`

	// GitHubPullRequest constrains GitHub pull request operations.
	GitHubPullRequest GitHubPullRequestScope `json:"githubPullRequest"`

	// PackagesInstall constrains package artifacts that may be downloaded for a run.
	// +optional
	PackagesInstall PackagesInstallScope `json:"packagesInstall,omitzero"`

	// EgressProfiles lists the named egress profiles available to templates.
	// +kubebuilder:validation:MaxItems=32
	EgressProfiles []string `json:"egressProfiles"`

	// Budgets optionally bound consumption per capability and AgentRun.
	// Omitted capabilities have no consumption ceiling.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^(kubernetes[.]read|github[.]pull_request|model[.]inference|network[.]egress|packages[.]install|mcp[.][a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)$'))",message="budget keys must be native or named MCP capabilities"
	Budgets map[CapabilityKind]EndpointBudget `json:"budgets,omitempty"`

	// ResourceBounds caps the resources selected by an AgentRuntime.
	ResourceBounds ResourceBounds `json:"resourceBounds"`

	// MaxExecutionDuration is the longest an AgentRun may execute. Omit it
	// for no deadline from the policy: work the policy's users start runs
	// until it finishes, is stopped or meets a session's own deadline.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	MaxExecutionDuration metav1.Duration `json:"maxExecutionDuration,omitzero"` // omitzero, not omitempty: "0s" is rejected, and unset means no deadline

	// RetentionTTL is how long terminal AgentRuns are retained.
	// +optional
	// +kubebuilder:default="720h"
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	RetentionTTL metav1.Duration `json:"retentionTTL,omitzero"`

	// MaxActiveRuns caps how many AgentRuns admitted under this policy can be
	// Admitted or Running at once. Templates that share the policy share the
	// cap. A run that would exceed it stays Queued; it is never denied.
	// Unset means no per-policy limit.
	//
	// The Maximum keeps the value inside int32: the API server would otherwise
	// accept a larger number that no AgentPolicy informer can decode. 10000 is
	// far above any realistic per-policy concurrency.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	MaxActiveRuns *int32 `json:"maxActiveRuns,omitempty"`

	// MaxModelCallSeconds lowers the longest one model call of a run may
	// stream, in seconds. The gateway's own maximum applies when it is lower
	// or when this is unset; this field can never raise it. 3600 is the
	// highest gateway maximum.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	MaxModelCallSeconds *int32 `json:"maxModelCallSeconds,omitempty"`
}

// CapabilityKind identifies an operation that may be granted to an AgentRun.
// +kubebuilder:validation:MaxLength=67
// +kubebuilder:validation:Pattern=`^(kubernetes[.]read|github[.]pull_request|model[.]inference|network[.]egress|packages[.]install|mcp[.][a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)$`
// +kubebuilder:validation:XValidation:rule="self != 'mcp.sproozi'",message="mcp.sproozi is reserved for the Sproozi control connection"
type CapabilityKind string

// ControlMCPServer names the Sproozi control connection every managed execution
// receives. It is not a grantable capability and no registration may use it.
const ControlMCPServer = nativeconfig.ControlMCPServer

// MCPServerName identifies a configured MCP grant without admitting arbitrary
// capability strings or treating tool installation as authority.
func (c CapabilityKind) MCPServerName() (string, bool) {
	if !strings.HasPrefix(string(c), "mcp.") {
		return "", false
	}
	name := strings.TrimPrefix(string(c), "mcp.")
	return name, name != ControlMCPServer && len(validation.IsDNS1123Label(name)) == 0
}

// MCPServerScope grants only explicitly named tools of a registered server.
type MCPServerScope struct {
	// Tools is a default-deny map, not a copy of the server's discovered catalogue.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=128
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[A-Za-z0-9_.-]{1,128}$'))",message="invalid MCP tool name"
	Tools map[string]MCPToolScope `json:"tools"`
}

// MCPToolScope adds argument predicates to the discovered input schema.
type MCPToolScope struct {
	// Arguments is an optional JSON Schema restriction. It cannot replace the
	// upstream input schema or establish the tool's service semantics.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Arguments *runtime.RawExtension `json:"arguments,omitempty"`
}

const (
	CapabilityKubernetesRead    CapabilityKind = "kubernetes.read"
	CapabilityGitHubPullRequest CapabilityKind = "github.pull_request"
	CapabilityModelInference    CapabilityKind = "model.inference"
	CapabilityNetworkEgress     CapabilityKind = "network.egress"
	CapabilityPackagesInstall   CapabilityKind = "packages.install"
)

// KubernetesReadScope limits Kubernetes namespaces and resources.
type KubernetesReadScope struct {
	// Namespaces lists target namespaces the AgentRun may read.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:MinItems=1
	Namespaces []string `json:"namespaces"`

	// Resources lists Kubernetes resources and subresources the AgentRun may read.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:MinItems=1
	Resources []KubernetesReadResource `json:"resources"`
}

// KubernetesReadResource is one safe resource/subresource that an AgentRun may inspect.
// +kubebuilder:validation:Enum=pods;pods/log;events;services;deployments;replicasets;statefulsets
type KubernetesReadResource string

const (
	KubernetesReadPods         KubernetesReadResource = "pods"
	KubernetesReadPodLogs      KubernetesReadResource = "pods/log"
	KubernetesReadEvents       KubernetesReadResource = "events"
	KubernetesReadServices     KubernetesReadResource = "services"
	KubernetesReadDeployments  KubernetesReadResource = "deployments"
	KubernetesReadReplicaSets  KubernetesReadResource = "replicasets"
	KubernetesReadStatefulSets KubernetesReadResource = "statefulsets"
)

// GitHubPullRequestScope limits repositories where an AgentRun may open pull requests.
type GitHubPullRequestScope struct {
	// Repositories lists repositories in owner/name form.
	// +kubebuilder:validation:MaxItems=64
	Repositories []string `json:"repositories"`

	// AllowedBaseBranches lists the only target branches for created pull requests.
	// +kubebuilder:validation:MaxItems=32
	AllowedBaseBranches []string `json:"allowedBaseBranches"`
}

// PackageEcosystem identifies a supported package registry protocol.
// +kubebuilder:validation:Enum=pypi
type PackageEcosystem string

const PackageEcosystemPyPI PackageEcosystem = "pypi"

// PackagesInstallScope is an explicit allow-list for verified package artifacts.
// An empty scope grants no package-install authority, even when the capability is
// listed in AllowedCapabilities.
type PackagesInstallScope struct {
	// Ecosystems lists the supported registries for this scope.
	// +kubebuilder:validation:MaxItems=8
	Ecosystems []PackageEcosystem `json:"ecosystems"`

	// Artifacts is the complete set of wheels and locked dependencies allowed.
	// +kubebuilder:validation:MaxItems=128
	Artifacts []PackageArtifact `json:"artifacts"`

	// AllowSourceBuilds must remain false for the wheel-only implementation.
	// +optional
	AllowSourceBuilds bool `json:"allowSourceBuilds,omitempty"`

	// MaxDownloadBytes caps each artifact response, including metadata responses.
	// The 1 TiB Maximum keeps the value inside int64, which the API server
	// would otherwise not enforce.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1099511627776
	MaxDownloadBytes int64 `json:"maxDownloadBytes"`
}

// PackageArtifact is one exact package identity and SHA-256 digest.
type PackageArtifact struct {
	// Name is the normalized package name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+([._-][a-z0-9]+)*$`
	Name string `json:"name"`
	// Version is an exact PEP 440 version string.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Version string `json:"version"`
	// SHA256 is the lowercase hexadecimal digest of the wheel bytes.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`
	// Filename is the exact wheel filename advertised by registry metadata.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Filename string `json:"filename"`
	// Dependencies contains the complete locked dependency identities.
	// +kubebuilder:validation:MaxItems=64
	Dependencies []PackageDependency `json:"dependencies,omitempty"`
}

// PackageDependency identifies a dependency that must also be present in Artifacts.
type PackageDependency struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// EndpointBudget bounds one capability's consumption for an AgentRun.
// Models consume tokens; other endpoints consume upstream requests.
// +kubebuilder:validation:XValidation:rule="self.maxUnits > 0 || self.maxCostMicros > 0",message="at least one budget limit must be positive"
type EndpointBudget struct {
	// MaxUnits is the consumption ceiling; zero leaves units uncapped.
	// Both limits have a Maximum of 10^15 so the API server cannot store a
	// value that overflows int64, and so JSON clients read it exactly.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000000000000
	MaxUnits int64 `json:"maxUnits"`
	// MaxCostMicros is the ceiling in millionths of a US dollar; zero is uncapped.
	// Only endpoints with trusted pricing can consume a monetary budget.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000000000000
	MaxCostMicros int64 `json:"maxCostMicros"`
}

// ResourceBounds caps resources used by an AgentRuntime.
type ResourceBounds struct {
	// Max is the maximum permitted resource quantity for each resource name.
	Max corev1.ResourceList `json:"max"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Max Active",type=integer,JSONPath=`.spec.maxActiveRuns`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Capabilities",type=string,JSONPath=`.spec.allowedCapabilities`,priority=1

// AgentPolicy is the Schema for the agentpolicies API
type AgentPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of AgentPolicy
	// +required
	Spec AgentPolicySpec `json:"spec"`
}

// +kubebuilder:object:root=true

// AgentPolicyList contains a list of AgentPolicy
type AgentPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []AgentPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &AgentPolicy{}, &AgentPolicyList{})
		return nil
	})
}
