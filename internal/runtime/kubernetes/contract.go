package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/agentcontract"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
)

const (
	clientAuthPlaceholder  = "sproozi-local-placeholder"
	kubeconfigContextName  = "sproozi"
	contractVolumeName     = "contract"
	gatewayTokenVolumeName = "gateway-token"
	appsAPIGroup           = "apps"
)

const (
	contractConfigMapKey   = "input.json"
	kubeconfigConfigMapKey = "kubeconfig"
)

// BuildAgentContract constructs the single strict runner input for an admitted run.
func BuildAgentContract(run *sprooziv1alpha1.AgentRun, tmpl *sprooziv1alpha1.AgentTemplate, rt *sprooziv1alpha1.AgentRuntime) (agentcontract.Input, error) {
	eventContext, err := json.Marshal(run.Spec.EventContext)
	if err != nil {
		return agentcontract.Input{}, fmt.Errorf("encode event context: %w", err)
	}
	if bytes.Equal(eventContext, []byte("null")) {
		eventContext = []byte("{}")
	}
	input := agentcontract.Input{
		Version:      agentcontract.Version,
		Run:          agentcontract.RunIdentity{Namespace: run.Namespace, Name: run.Name, UID: string(run.UID)},
		Trusted:      agentcontract.TrustedInput{Instructions: tmpl.Spec.Instructions},
		Untrusted:    agentcontract.UntrustedInput{Task: run.Spec.Task, EventContext: eventContext},
		Capabilities: capabilityNames(run.Spec.Capabilities),
		Workspace:    workspaceDirectory,
		Gateway:      agentcontract.GatewayBinding{Endpoint: rt.Spec.GatewayEndpoint, TokenPath: gatewayTokenPath},
	}
	if tmpl.Annotations[registry.ManagedTemplateAnnotation] == managedTemplateEnabledValue {
		input.Workspace = "/workspace/session/workspace"
	}
	if err := input.Validate(); err != nil {
		return agentcontract.Input{}, err
	}
	return input, nil
}

// EnsureAgentContract writes an immutable ConfigMap before the agent Pod exists.
// A pre-existing differing document is an identity collision and fails closed.
func EnsureAgentContract(ctx context.Context, c client.Client, run *sprooziv1alpha1.AgentRun, tmpl *sprooziv1alpha1.AgentTemplate, rt *sprooziv1alpha1.AgentRuntime) error {
	input, err := BuildAgentContract(run, tmpl, rt)
	if err != nil {
		return err
	}
	document, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode agent contract: %w", err)
	}
	kubeconfig, err := generatedKubeconfig()
	if err != nil {
		return err
	}
	wanted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: RunName(run.UID), Namespace: AgentsNamespace, Labels: map[string]string{
			RunLabel: run.Name, RunNamespaceLabel: run.Namespace, RunUIDLabel: string(run.UID), ManagedByLabel: ManagedByValue,
		}},
		Immutable: ptrTo(true),
		Data: map[string]string{
			contractConfigMapKey:   string(document),
			kubeconfigConfigMapKey: kubeconfig,
		},
	}
	if err = addManagedNativeContract(ctx, c, run, tmpl, rt, wanted); err != nil {
		return err
	}
	request, err := json.Marshal(input.Untrusted)
	if err != nil {
		return fmt.Errorf("encode untrusted request: %w", err)
	}
	files, err := harness.ContractFiles(rt.Spec.ClientConfig.Harness, input.Capabilities, rt.Spec.GatewayEndpoint,
		input.Trusted.Instructions, string(request))
	if err != nil {
		return err
	}
	maps.Copy(wanted.Data, files)
	if err := c.Create(ctx, wanted); err == nil {
		return nil
	} else if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var existing corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKeyFromObject(wanted), &existing); err != nil {
		return err
	}
	if existing.Immutable == nil || !*existing.Immutable || existing.Labels[RunUIDLabel] != string(run.UID) {
		return fmt.Errorf("existing agent contract %s is not this run's immutable contract", wanted.Name)
	}
	// A run whose Pod was not created at the first attempt keeps the contract
	// written then. No retry can change it once the runtime or template has.
	if !maps.Equal(existing.Data, wanted.Data) || !maps.EqualFunc(existing.BinaryData, wanted.BinaryData, bytes.Equal) {
		return fmt.Errorf("%w: agent contract %s was written before the run's AgentRuntime or AgentTemplate changed and cannot be rewritten; submit a new run",
			ErrInvalidRuntime, wanted.Name)
	}
	return nil
}

func generatedKubeconfig() (string, error) {
	config := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{kubeconfigContextName: {
			Server: "https://kubernetes.default.svc",
			// The gateway terminates the inspected TLS session. The workload
			// trusts only the administrator-owned gateway CA and never receives a
			// Kubernetes API credential or direct API-server route.
			CertificateAuthority: trustBundlePath,
		}},
		// A non-secret placeholder prevents kubectl's interactive credential
		// prompt. Only the outer proxy's projected Run token authenticates work;
		// the shared transport strips this inner Authorization header.
		AuthInfos: map[string]*clientcmdapi.AuthInfo{kubeconfigContextName: {Token: clientAuthPlaceholder}},
		Contexts: map[string]*clientcmdapi.Context{kubeconfigContextName: {
			Cluster:  kubeconfigContextName,
			AuthInfo: kubeconfigContextName,
		}},
		CurrentContext: kubeconfigContextName,
	}
	document, err := clientcmd.Write(config)
	if err != nil {
		return "", fmt.Errorf("encode static kubeconfig: %w", err)
	}
	return string(document), nil
}

// RevokeAgentContract removes the run-owned contract after its Pod has stopped.
// live confirms a cached NotFound, which would otherwise end release with the
// contract left in place.
func RevokeAgentContract(ctx context.Context, c client.Client, live client.Reader, run *sprooziv1alpha1.AgentRun, expectedUID ...string) error {
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: RunName(run.UID), Namespace: AgentsNamespace}}
	var existing corev1.ConfigMap
	if err := GetConfirmingAbsence(ctx, c, live, client.ObjectKeyFromObject(configMap), &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if len(expectedUID) > 0 && !ownedByRun(&existing, expectedUID[0]) {
		return nil
	}
	if err := c.Delete(ctx, &existing, client.Preconditions{UID: &existing.UID, ResourceVersion: &existing.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func capabilityNames(capabilities []sprooziv1alpha1.CapabilityKind) []string {
	result := make([]string, len(capabilities))
	for i, capability := range capabilities {
		result[i] = string(capability)
	}
	return result
}
