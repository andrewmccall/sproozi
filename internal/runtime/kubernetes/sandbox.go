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
package kubernetes

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/harness"
	"k8s.io/apimachinery/pkg/api/resource"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/agentcontract"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
)

const (
	agentContainerName  = sandboxpod.AgentContainer
	gatewayTokenPath    = "/var/run/sproozi/tokens/gateway/token"
	trustBundlePath     = "/etc/sproozi/trust/ca-bundle.pem"
	kubeconfigPath      = "/etc/sproozi/kubeconfig"
	maxTrustBundleBytes = 1 << 20
	// The kubelet refreshes the projected gateway token before it expires.
	// A managed session's gateway forwarder reads the current token for each
	// connection, so it outlives any one token. A runtime command that reads
	// the token once, as the ordinary AgentRun examples do, keeps the gateway
	// for this long after its Pod starts. Gateway authorization re-reads the
	// live AgentRun on every request, so cancellation and terminal-state
	// revocation do not depend on token expiry.
	gatewayTokenExpirationSeconds int64 = 2 * 60 * 60
)

// SandboxStatus represents the observed lifecycle phase of a Sandbox Pod.
type SandboxStatus string

const (
	SandboxStatusPending   SandboxStatus = "Pending"
	SandboxStatusRunning   SandboxStatus = "Running"
	SandboxStatusSucceeded SandboxStatus = "Succeeded"
	SandboxStatusFailed    SandboxStatus = "Failed"
	// SandboxStatusAbsent means a successful read established that the Pod is missing.
	SandboxStatusAbsent SandboxStatus = "Absent"
	// SandboxStatusUnknown means an existing Pod has an uncertain lifecycle phase.
	SandboxStatusUnknown SandboxStatus = "Unknown"
)

// AllSandboxStatuses lists every SandboxStatus. Add a new constant here too:
// tests run each status through every decision point that acts on one.
var AllSandboxStatuses = []SandboxStatus{
	SandboxStatusPending,
	SandboxStatusRunning,
	SandboxStatusSucceeded,
	SandboxStatusFailed,
	SandboxStatusAbsent,
	SandboxStatusUnknown,
}

// ErrInvalidRuntime marks an AgentRuntime that cannot launch a sandbox until an
// operator fixes it. Other ValidateRuntime errors are transient.
var ErrInvalidRuntime = errors.New("cannot launch a sandbox")

// SandboxClient abstracts Sandbox Pod lifecycle operations for unit-testable reconciliation.
type SandboxClient interface {
	// ValidateRuntime checks that rt can launch a sandbox. Run admission calls
	// it so an unlaunchable runtime fails the run before it counts against a
	// concurrency cap. binding is the session registration the run is bound
	// to, nil for an ordinary run. When BuildsManagedPod(binding), the
	// sandbox is built by EnsureManaged and the runtime must also pass
	// ValidateManagedRuntime for the binding's harness. Errors wrapping
	// ErrInvalidRuntime are permanent.
	ValidateRuntime(ctx context.Context, rt *sprooziv1alpha1.AgentRuntime, binding *registry.Record) error

	// Ensure creates the Sandbox Pod if it does not already exist. Idempotent.
	// rt must already have passed ValidateRuntime.
	// Returns the sandbox name (always RunName(run.UID)). An error wrapping
	// ErrInvalidRuntime means the API server refused the Pod, or its login
	// claim, for what it asks for, which ValidateRuntime cannot always
	// foresee. Any other error may clear, so the caller retries.
	Ensure(ctx context.Context, run *sprooziv1alpha1.AgentRun, rt *sprooziv1alpha1.AgentRuntime) (string, error)

	// GetStatus returns the current lifecycle status of the named Sandbox.
	// Returns SandboxStatusAbsent if the Pod does not exist.
	GetStatus(ctx context.Context, name string) (SandboxStatus, error)

	// GetCompletion observes actual exit and optional untrusted result from one
	// UID-owned Pod read. Only valid when the agent container has terminated.
	GetCompletion(ctx context.Context, name, runUID string) (SandboxCompletion, error)

	// DeleteForRun removes the named Sandbox only while it still belongs to
	// runUID. NotFound is success.
	DeleteForRun(ctx context.Context, name, runUID string) error
}

// SandboxCompletion is one terminal container observation. Result may be nil
// even when ExitCode is zero; output availability is independent of success.
type SandboxCompletion struct {
	ExitCode int32
	Result   *sprooziv1alpha1.AgentRunResult
}

// IsQuotaExceeded reports whether err is a namespace ResourceQuota rejecting
// a create because the quota is used up. Such a rejection can clear when other
// workloads finish, so callers retry rather than fail.
func IsQuotaExceeded(err error) bool {
	return err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

// isRefused reports whether the API server refused a create because of what
// the object asks for: it fails API validation, or admission denies it (Pod
// Security, a missing RuntimeClass or PriorityClass, a LimitRange, a policy or
// a webhook's denial). None of these clears until the runtime or the cluster's
// configuration changes, so retrying would hold the run's place under its caps
// for nothing. Every other error is retried, as is one whose class is unclear.
func isRefused(err error) bool {
	switch {
	case apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse):
		// Not the API server's own answer, for example a proxy's.
		return false
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		// A webhook that denies without a code is answered with 400.
		return true
	case apierrors.IsForbidden(err):
		return !isAuthorizationDenial(err) && !isPassingDenial(err)
	}
	return false
}

// isAuthorizationDenial reports whether a Forbidden create is the caller's own
// missing permission. Authorization runs before the body is read, so its
// status names the resource but no object; an admission plugin's names the
// object, and a webhook's denial has no details unless the webhook sets them.
func isAuthorizationDenial(err error) bool {
	status, ok := errors.AsType[*apierrors.StatusError](err)
	if !ok {
		return false
	}
	details := status.ErrStatus.Details
	return details != nil && details.Kind != "" && details.Name == ""
}

// passingDenials are the texts of admission denials that say nothing about the
// object and clear by themselves. Kubernetes gives them the same status reason
// and details as a lasting denial, so only the text tells them apart.
var passingDenials = []string{
	"not yet ready to handle request",  // an admission plugin is still starting
	"status unknown for quota",         // a new ResourceQuota is not yet counted
	"error looking up service account", // the run's own ServiceAccount cannot be read
}

func isPassingDenial(err error) bool {
	return IsQuotaExceeded(err) || apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) ||
		slices.ContainsFunc(passingDenials, func(text string) bool { return strings.Contains(err.Error(), text) })
}

// PodSandboxClient implements SandboxClient using a Kubernetes Pod.
type PodSandboxClient struct {
	c client.Client
	// live reads the API server directly. The cache can lag a Pod just
	// created, so every NotFound from c that the adapter acts on (a run ended
	// as absent, a Pod re-created or a delete skipped) is confirmed with it.
	live client.Reader
	// resolveGateway maps the runtime's gateway host to the address written
	// into each sandbox's hosts file.
	resolveGateway GatewayResolver
}

// NewPodSandboxClient returns the Pod-backed execution adapter. live must read
// the API server directly, not through the cache that backs c.
func NewPodSandboxClient(c client.Client, live client.Reader) *PodSandboxClient {
	return &PodSandboxClient{c: c, live: live, resolveGateway: LookupGateway}
}

// WithGatewayResolver replaces how the gateway host is resolved. Tests use it
// where the cluster's service names do not resolve.
func (p *PodSandboxClient) WithGatewayResolver(resolve GatewayResolver) *PodSandboxClient {
	p.resolveGateway = resolve
	return p
}

// ValidateRuntime checks the Pod template, the managed rules when a managed
// Pod will be built, and the trust bundle ConfigMap it mounts.
func (p *PodSandboxClient) ValidateRuntime(ctx context.Context, rt *sprooziv1alpha1.AgentRuntime, binding *registry.Record) error {
	if err := validateRuntimeTemplate(rt, binding); err != nil {
		return err
	}
	return validateRuntimeTrustBundle(ctx, p.live, rt)
}

// validateRuntimeTemplate is the template part of ValidateRuntime, shared by
// every SandboxClient here so that none can apply different rules.
func validateRuntimeTemplate(rt *sprooziv1alpha1.AgentRuntime, binding *registry.Record) error {
	if BuildsManagedPod(binding) {
		return ValidateManagedTemplate(rt, binding.Harness)
	}
	return validateTemplate(rt)
}

// validateTemplate applies the runtime's template rules and the namespace
// rule of its sign-in Secret. Errors wrap ErrInvalidRuntime.
func validateTemplate(rt *sprooziv1alpha1.AgentRuntime) error {
	if err := rt.Spec.ValidateRuntimeTemplate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRuntime, err)
	}
	if signIn := rt.Spec.ClientConfig.SignIn; signIn != nil && signIn.SecretName != "" &&
		!strings.HasPrefix(signIn.SecretName, signInPrefix(rt)) {
		return fmt.Errorf("%w: clientConfig.signIn.secretName %q must start with %q, the runtime's namespace, "+
			"so that no other namespace's runtime can mount it: recreate the Secret in %s as %s<name> and set secretName to that name",
			ErrInvalidRuntime, signIn.SecretName, signInPrefix(rt), AgentsNamespace, signInPrefix(rt))
	}
	return nil
}

// ValidateManagedTemplate is the template part of ValidateRuntime for a
// managed Pod of the registered harness: the template rules, then
// ValidateManagedRuntime. Errors wrap ErrInvalidRuntime. The remote
// executor's placement applies it before it creates a run.
func ValidateManagedTemplate(rt *sprooziv1alpha1.AgentRuntime, registered harness.NativeKind) error {
	if err := validateTemplate(rt); err != nil {
		return err
	}
	if err := ValidateManagedRuntime(&rt.Spec, registered); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRuntime, err)
	}
	return nil
}

// RuntimeInvalidMessage is the user-facing text for a runtime that err, from
// ValidateRuntime or ValidateManagedRuntime, says cannot launch a sandbox: the
// Ready message of a run failed with RuntimeInvalid, and the reason the remote
// executor gives when it refuses such a start.
func RuntimeInvalidMessage(rt *sprooziv1alpha1.AgentRuntime, err error) string {
	if !errors.Is(err, ErrInvalidRuntime) {
		err = fmt.Errorf("%w: %w", ErrInvalidRuntime, err)
	}
	return fmt.Sprintf("AgentRuntime %s: %v", rt.Name, err)
}

// Ensure creates the Sandbox Pod if it does not already exist. Idempotent.
func (p *PodSandboxClient) Ensure(ctx context.Context, run *sprooziv1alpha1.AgentRun, rt *sprooziv1alpha1.AgentRuntime) (string, error) {
	saName := run.Status.Identity.ServiceAccountName
	pod := BuildPodSpec(run, rt, saName)
	return p.ensurePod(ctx, pod, rt)
}

func (p *PodSandboxClient) ensurePod(ctx context.Context, pod *corev1.Pod, rt *sprooziv1alpha1.AgentRuntime) (string, error) {
	gatewayEndpoint := rt.Spec.GatewayEndpoint
	// A sandbox that already exists keeps the gateway address it was created
	// with, so re-checking it must not depend on the resolver: an outage would
	// otherwise stop the controller from observing a running or finished Pod.
	var existing corev1.Pod
	err := GetConfirmingAbsence(ctx, p.c, p.live, client.ObjectKeyFromObject(pod), &existing)
	if err == nil {
		return pod.Name, p.adoptExisting(ctx, pod, &existing, gatewayEndpoint)
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	if err := PinGateway(ctx, pod, gatewayEndpoint, p.resolveGateway); err != nil {
		return "", err
	}
	if err := p.ensureLoginClaim(ctx, pod, rt); err != nil {
		return "", err
	}
	if err := p.c.Create(ctx, pod); err != nil {
		if isRefused(err) {
			return "", fmt.Errorf("%w: the API server refused the sandbox Pod: %w", ErrInvalidRuntime, err)
		}
		if !apierrors.IsAlreadyExists(err) {
			return "", err
		}
		// A cached read can miss a Pod created moments ago.
		if getErr := p.live.Get(ctx, client.ObjectKeyFromObject(pod), &existing); getErr != nil {
			return "", getErr
		}
		return pod.Name, validateExistingSandbox(&existing, pod)
	}
	return pod.Name, nil
}

// adoptExisting accepts a same-named Pod only if it is the hardened sandbox
// this controller would build. Names are derived from a run UID, but an
// attacker or stale controller may have created an object before this
// reconciliation; accepting it would let an arbitrary Pod replace the sandbox.
// The gateway address is taken from the Pod itself, never re-resolved: only a
// Pod that pins exactly the gateway host is accepted.
func (p *PodSandboxClient) adoptExisting(ctx context.Context, wanted, existing *corev1.Pod, gatewayEndpoint string) error {
	pinned := func(_ context.Context, host string) (string, error) {
		aliases := existing.Spec.HostAliases
		if len(aliases) == 1 && slices.Equal(aliases[0].Hostnames, []string{host}) && net.ParseIP(aliases[0].IP) != nil {
			return aliases[0].IP, nil
		}
		return "", fmt.Errorf("existing sandbox %s has unsafe Pod settings: hostAliases", wanted.Name)
	}
	if err := PinGateway(ctx, wanted, gatewayEndpoint, pinned); err != nil {
		return err
	}
	return validateExistingSandbox(existing, wanted)
}

func validateExistingSandbox(existing, wanted *corev1.Pod) error {
	if existing.Namespace != AgentsNamespace || existing.Name != wanted.Name || !existing.DeletionTimestamp.IsZero() {
		return fmt.Errorf("existing sandbox %s is not an active run object", wanted.Name)
	}
	if slices.Contains(wanted.Finalizers, ManagedWriterFenceFinalizer) && !slices.Contains(existing.Finalizers, ManagedWriterFenceFinalizer) {
		return fmt.Errorf("existing managed sandbox %s lacks writer fence retention", wanted.Name)
	}
	for key, value := range map[string]string{
		RunLabel:          wanted.Labels[RunLabel],
		RunNamespaceLabel: wanted.Labels[RunNamespaceLabel],
		RunUIDLabel:       wanted.Labels[RunUIDLabel],
		ManagedByLabel:    ManagedByValue,
	} {
		if existing.Labels[key] != value {
			return fmt.Errorf("existing sandbox %s has different run identity", wanted.Name)
		}
	}
	// The API server fills unset fields with defaults, so compare both specs
	// with the same defaults applied. Defaulting only fills unset fields: any
	// value set on the existing Pod is still compared. Semantic equality
	// compares Quantities by value: their cached string form depends on how and
	// when each copy was decoded or printed.
	e, w := *withAPIDefaults(&existing.Spec), *withAPIDefaults(&wanted.Spec)
	w.HostAliases = keepPinnedAddress(e.HostAliases, w.HostAliases)
	var differs []string
	for field, same := range map[string]bool{
		"serviceAccountName":           e.ServiceAccountName == w.ServiceAccountName,
		"automountServiceAccountToken": e.AutomountServiceAccountToken != nil && reflect.DeepEqual(e.AutomountServiceAccountToken, w.AutomountServiceAccountToken),
		"hostNamespaces":               e.HostNetwork == w.HostNetwork && e.HostPID == w.HostPID && e.HostIPC == w.HostIPC,
		"shareProcessNamespace":        e.ShareProcessNamespace == nil || !*e.ShareProcessNamespace,
		"restartPolicy":                e.RestartPolicy == w.RestartPolicy,
		"securityContext":              reflect.DeepEqual(e.SecurityContext, w.SecurityContext),
		"runtimeClassName":             reflect.DeepEqual(e.RuntimeClassName, w.RuntimeClassName),
		"containers":                   apiequality.Semantic.DeepEqual(e.Containers, w.Containers),
		"initContainers":               apiequality.Semantic.DeepEqual(e.InitContainers, w.InitContainers),
		"ephemeralContainers":          apiequality.Semantic.DeepEqual(e.EphemeralContainers, w.EphemeralContainers),
		"volumes":                      apiequality.Semantic.DeepEqual(e.Volumes, w.Volumes),
		"dns":                          e.DNSPolicy == w.DNSPolicy && reflect.DeepEqual(e.DNSConfig, w.DNSConfig),
		"hostAliases":                  reflect.DeepEqual(e.HostAliases, w.HostAliases),
		"hostname":                     e.Hostname == w.Hostname,
		"hostUsers":                    reflect.DeepEqual(e.HostUsers, w.HostUsers),
	} {
		if !same {
			differs = append(differs, field)
		}
	}
	if len(differs) > 0 {
		slices.Sort(differs)
		return fmt.Errorf("existing sandbox %s has unsafe Pod settings: %s", wanted.Name, strings.Join(differs, ", "))
	}
	return nil
}

// keepPinnedAddress returns wanted with the existing Pod's gateway address
// when both pin the same single host. The address was resolved when the Pod
// was created and cannot change for its life; a later lookup may answer
// differently (a recreated Service, several A records) and must not turn the
// controller's own Pod into a mismatch.
func keepPinnedAddress(existing, wanted []corev1.HostAlias) []corev1.HostAlias {
	if len(existing) != 1 || len(wanted) != 1 || net.ParseIP(existing[0].IP) == nil ||
		!slices.Equal(existing[0].Hostnames, wanted[0].Hostnames) {
		return wanted
	}
	return []corev1.HostAlias{{IP: existing[0].IP, Hostnames: wanted[0].Hostnames}}
}

// withAPIDefaults returns a copy of spec with the defaults the API server
// applies to the fields validateExistingSandbox compares. A runtime template may
// leave these unset, for example a probe's thresholds or a ConfigMap volume's
// mode, and the stored Pod then differs from the built one only by defaults.
func withAPIDefaults(spec *corev1.PodSpec) *corev1.PodSpec {
	out := spec.DeepCopy()
	for i := range out.Containers {
		defaultContainer(&out.Containers[i])
	}
	for i := range out.InitContainers {
		defaultContainer(&out.InitContainers[i])
	}
	for i := range out.Volumes {
		defaultVolume(&out.Volumes[i].VolumeSource)
	}
	return out
}

func defaultContainer(c *corev1.Container) {
	if c.ImagePullPolicy == "" {
		c.ImagePullPolicy = corev1.PullIfNotPresent
		if !strings.Contains(c.Image, "@") {
			if _, tag, found := strings.Cut(c.Image[strings.LastIndex(c.Image, "/")+1:], ":"); !found || tag == "latest" {
				c.ImagePullPolicy = corev1.PullAlways
			}
		}
	}
	if c.TerminationMessagePath == "" {
		c.TerminationMessagePath = corev1.TerminationMessagePathDefault
	}
	if c.TerminationMessagePolicy == "" {
		c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}
	for i := range c.Ports {
		if c.Ports[i].Protocol == "" {
			c.Ports[i].Protocol = corev1.ProtocolTCP
		}
	}
	for i := range c.Env {
		if from := c.Env[i].ValueFrom; from != nil {
			defaultFieldRef(from.FieldRef)
		}
	}
	for _, probe := range []*corev1.Probe{c.LivenessProbe, c.ReadinessProbe, c.StartupProbe} {
		if probe == nil {
			continue
		}
		defaultHTTPGet(probe.HTTPGet)
		if probe.TimeoutSeconds == 0 {
			probe.TimeoutSeconds = 1
		}
		if probe.PeriodSeconds == 0 {
			probe.PeriodSeconds = 10
		}
		if probe.SuccessThreshold == 0 {
			probe.SuccessThreshold = 1
		}
		if probe.FailureThreshold == 0 {
			probe.FailureThreshold = 3
		}
	}
	if c.Lifecycle != nil {
		for _, handler := range []*corev1.LifecycleHandler{c.Lifecycle.PostStart, c.Lifecycle.PreStop} {
			if handler != nil {
				defaultHTTPGet(handler.HTTPGet)
			}
		}
	}
}

func defaultHTTPGet(action *corev1.HTTPGetAction) {
	if action == nil {
		return
	}
	if action.Path == "" {
		action.Path = "/"
	}
	if action.Scheme == "" {
		action.Scheme = corev1.URISchemeHTTP
	}
}

func defaultFieldRef(ref *corev1.ObjectFieldSelector) {
	if ref != nil && ref.APIVersion == "" {
		ref.APIVersion = "v1"
	}
}

func defaultVolume(source *corev1.VolumeSource) {
	mode := corev1.ConfigMapVolumeSourceDefaultMode
	switch {
	case source.ConfigMap != nil && source.ConfigMap.DefaultMode == nil:
		source.ConfigMap.DefaultMode = &mode
	case source.Secret != nil && source.Secret.DefaultMode == nil:
		source.Secret.DefaultMode = &mode
	case source.DownwardAPI != nil:
		if source.DownwardAPI.DefaultMode == nil {
			source.DownwardAPI.DefaultMode = &mode
		}
		for i := range source.DownwardAPI.Items {
			defaultFieldRef(source.DownwardAPI.Items[i].FieldRef)
		}
	case source.Projected != nil:
		if source.Projected.DefaultMode == nil {
			source.Projected.DefaultMode = &mode
		}
		for i := range source.Projected.Sources {
			projection := &source.Projected.Sources[i]
			if token := projection.ServiceAccountToken; token != nil && token.ExpirationSeconds == nil {
				expiration := int64(3600)
				token.ExpirationSeconds = &expiration
			}
			if projection.DownwardAPI != nil {
				for j := range projection.DownwardAPI.Items {
					defaultFieldRef(projection.DownwardAPI.Items[j].FieldRef)
				}
			}
		}
	}
}

// GetStatus returns the current lifecycle status of the named Sandbox.
func (p *PodSandboxClient) GetStatus(ctx context.Context, name string) (SandboxStatus, error) {
	var pod corev1.Pod
	if err := GetConfirmingAbsence(ctx, p.c, p.live, client.ObjectKey{Namespace: AgentsNamespace, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return SandboxStatusAbsent, nil
		}
		return SandboxStatusUnknown, err
	}
	switch sandboxpod.Observe(&pod).Phase {
	case corev1.PodPending:
		return SandboxStatusPending, nil
	case corev1.PodRunning:
		return SandboxStatusRunning, nil
	case corev1.PodSucceeded:
		return SandboxStatusSucceeded, nil
	case corev1.PodFailed:
		return SandboxStatusFailed, nil
	default:
		return SandboxStatusUnknown, nil
	}
}

// GetCompletion reads exit and bounded result from the same owned Pod incarnation.
func (p *PodSandboxClient) GetCompletion(ctx context.Context, name, runUID string) (SandboxCompletion, error) {
	var pod corev1.Pod
	if err := p.c.Get(ctx, client.ObjectKey{Namespace: AgentsNamespace, Name: name}, &pod); err != nil {
		return SandboxCompletion{}, err
	}
	if runUID == "" || !ownedByRun(&pod, runUID) {
		return SandboxCompletion{}, fmt.Errorf("sandbox does not belong to the expected run")
	}
	// FallbackToLogsOnError may expose logs rather than explicit publication.
	// Only the File policy establishes this result channel.
	resultFromFile := false
	for _, container := range pod.Spec.Containers {
		if container.Name == agentContainerName {
			resultFromFile = container.TerminationMessagePolicy == corev1.TerminationMessageReadFile
		}
	}

	// Any reported termination is the run's outcome, the kubelet's
	// placeholder for a lost container included: unlike a writer fence, a
	// run's result needs no proof that the container ended.
	ended := sandboxpod.Observe(&pod).Agent.Terminated
	if ended == nil {
		return SandboxCompletion{}, fmt.Errorf("agent container has not terminated")
	}
	completion := SandboxCompletion{ExitCode: ended.ExitCode}
	if !resultFromFile {
		return completion, nil
	}
	result, err := agentcontract.DecodeResult([]byte(ended.Message), runUID)
	if err == nil {
		completion.Result = &sprooziv1alpha1.AgentRunResult{Text: result.Text, Truncated: result.Truncated}
	}
	return completion, nil
}

// ErrSandboxTampered reports a run-named Pod whose identity labels changed.
var ErrSandboxTampered = errors.New("sandbox identity changed")

// DeleteForRun removes a sandbox only when its immutable run identity still
// matches. UID and resource-version preconditions make delete/recreate races
// fail safely rather than deleting a replacement Pod.
func (p *PodSandboxClient) DeleteForRun(ctx context.Context, name, runUID string) error {
	var pod corev1.Pod
	if err := GetConfirmingAbsence(ctx, p.c, p.live, client.ObjectKey{Namespace: AgentsNamespace, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !ownedByRun(&pod, runUID) {
		// The Pod has the run's name but no longer carries its identity:
		// someone changed its labels. It is not provably this run's sandbox,
		// so it is not deleted, but release must not report success while it
		// runs. The namespace's default-deny policy keeps it without egress.
		return fmt.Errorf("%w: sandbox Pod %s/%s no longer carries run %s's identity labels; inspect and delete it by hand",
			ErrSandboxTampered, AgentsNamespace, name, runUID)
	}
	if err := p.c.Delete(ctx, &pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// BuildPodSpec builds a Pod spec from the administrator-owned AgentRuntime and admitted identity.
// Run-controlled fields (image, security context, environment, pod template) are never
// accepted from the AgentRun spec. Untrusted task text is deliberately not injected into the
// environment; the runner will receive it through the versioned contract volume.
func BuildPodSpec(run *sprooziv1alpha1.AgentRun, rt *sprooziv1alpha1.AgentRuntime, saName string) *corev1.Pod {
	name := RunName(run.UID)

	sizeLimit := rt.Spec.EphemeralWorkspace.SizeLimit.DeepCopy()
	defaultMode := int32(0444)

	// Start with the administrator-owned template. AgentRun contributes only
	// identity and capability bindings below; it never supplies Pod structure.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: AgentsNamespace,
			Labels: map[string]string{
				RunLabel:          run.Name,
				RunNamespaceLabel: run.Namespace,
				RunUIDLabel:       string(run.UID),
				ManagedByLabel:    ManagedByValue,
			},
		},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{
				Name: contractVolumeName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: name},
					DefaultMode:          &defaultMode,
				}},
			}, {
				Name: "client-trust", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: &defaultMode,
					Sources: []corev1.VolumeProjection{
						{ConfigMap: &corev1.ConfigMapProjection{
							LocalObjectReference: corev1.LocalObjectReference{Name: rt.Spec.ClientConfig.TrustBundleConfigMap.Name},
							Items:                []corev1.KeyToPath{{Key: rt.Spec.ClientConfig.TrustBundleConfigMap.Key, Path: "ca-bundle.pem"}},
						}},
					},
				}},
			}, {
				Name: workspaceVolume,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						SizeLimit: &sizeLimit,
					},
				},
			}, {
				Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &sizeLimit}},
			}, {
				Name: "agent-home", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &sizeLimit}},
			}, {
				Name: gatewayTokenVolumeName, VolumeSource: tokenVolumeSource("sproozi-gateway", defaultMode),
			}},
		},
	}
	signIn := rt.Spec.ClientConfig.SignIn
	if signIn != nil {
		// An AgentRun has no session, so it signs in with the default login.
		source := corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: LoginClaim(rt, harness.DefaultLogin)}}
		if signIn.SecretName != "" {
			source = corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: signIn.SecretName, DefaultMode: &defaultMode,
				Items: []corev1.KeyToPath{{Key: signIn.Key, Path: signIn.Key}}}}
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: signInVolume, VolumeSource: source})
	}
	injectedVolumes := pod.Spec.Volumes
	pod.Spec = *rt.Spec.PodTemplate.Spec.DeepCopy()
	pod.Spec.ServiceAccountName = saName
	pod.Spec.AutomountServiceAccountToken = ptrTo(false)
	pod.Spec.HostNetwork, pod.Spec.HostPID, pod.Spec.HostIPC = false, false, false
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	pod.Spec.Volumes = append(pod.Spec.Volumes, injectedVolumes...)

	if rt.Spec.RuntimeClassName != "" {
		pod.Spec.RuntimeClassName = &rt.Spec.RuntimeClassName
	}
	workload := rt.Spec.WorkloadContainers
	if len(workload) == 0 {
		workload = []string{agentContainerName}
	}
	workloadSet := make(map[string]bool, len(workload))
	for _, name := range workload {
		workloadSet[name] = true
	}
	for i := range pod.Spec.Containers {
		if !workloadSet[pod.Spec.Containers[i].Name] {
			continue
		}
		c := &pod.Spec.Containers[i]
		c.Env = append(c.Env, corev1.EnvVar{Name: "SPROOZI_GATEWAY", Value: rt.Spec.GatewayEndpoint})
		// Only a client that reads its key from the Pod's environment gets the
		// placeholder, and a harness with its own sign-in gets none, which most
		// clients would prefer over that sign-in (ADRs 0047 and 0071).
		if signIn == nil {
			if key := harness.RunKeyEnvironment(rt.Spec.ClientConfig.Harness); key != "" {
				c.Env = append(c.Env, corev1.EnvVar{Name: key, Value: clientAuthPlaceholder})
			}
		} else {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "sign-in", MountPath: sprooziv1alpha1.SignInDirectory,
				ReadOnly: signIn.Claims == nil})
			if signIn.Env != "" {
				c.Env = append(c.Env, corev1.EnvVar{Name: signIn.Env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: signIn.SecretName}, Key: signIn.Key}}})
			}
		}
		c.Env = append(c.Env,
			corev1.EnvVar{Name: "OPENAI_BASE_URL", Value: "https://api.openai.com/v1"},
			corev1.EnvVar{Name: "SSL_CERT_FILE", Value: trustBundlePath},
			corev1.EnvVar{Name: "GIT_SSL_CAINFO", Value: trustBundlePath},
			corev1.EnvVar{Name: "NODE_EXTRA_CA_CERTS", Value: trustBundlePath},
			corev1.EnvVar{Name: "REQUESTS_CA_BUNDLE", Value: trustBundlePath},
			corev1.EnvVar{Name: "CURL_CA_BUNDLE", Value: trustBundlePath},
			corev1.EnvVar{Name: "KUBECONFIG", Value: kubeconfigPath},
			corev1.EnvVar{Name: "GH_HOST", Value: "github.com"},
			corev1.EnvVar{Name: "GH_TOKEN", Value: clientAuthPlaceholder},
			corev1.EnvVar{Name: "GH_PROMPT_DISABLED", Value: "1"},
			corev1.EnvVar{Name: "GH_NO_UPDATE_NOTIFIER", Value: "1"},
			corev1.EnvVar{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
		)
		c.VolumeMounts = append(c.VolumeMounts,
			corev1.VolumeMount{Name: contractVolumeName, MountPath: "/etc/sproozi/contract", ReadOnly: true},
			corev1.VolumeMount{Name: contractVolumeName, MountPath: kubeconfigPath, SubPath: kubeconfigConfigMapKey, ReadOnly: true},
			corev1.VolumeMount{Name: "client-trust", MountPath: "/etc/sproozi/trust", ReadOnly: true},
			corev1.VolumeMount{Name: workspaceVolume, MountPath: workspaceDirectory}, corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"},
			corev1.VolumeMount{Name: "agent-home", MountPath: "/home/agent"},
			gatewayTokenMount())
	}

	// Make API defaults explicit so re-reconciliation compares the admitted
	// Pod against the same canonical shape, without ignoring security fields.
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.ImagePullPolicy == "" {
			c.ImagePullPolicy = corev1.PullIfNotPresent
		}
		if c.TerminationMessagePath == "" {
			c.TerminationMessagePath = corev1.TerminationMessagePathDefault
		}
		if c.TerminationMessagePolicy == "" {
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}
		if c.Resources.Requests == nil {
			c.Resources.Requests = corev1.ResourceList{}
		}
		for name, limit := range c.Resources.Limits {
			if _, set := c.Resources.Requests[name]; !set {
				c.Resources.Requests[name] = limit.DeepCopy()
			}
		}
	}
	return pod
}

// validateRuntimeTrustBundle reads the bundle through live: a NotFound makes
// the runtime invalid and fails the run, so a lagging cache must not decide it.
func validateRuntimeTrustBundle(ctx context.Context, live client.Reader, rt *sprooziv1alpha1.AgentRuntime) error {
	reference := rt.Spec.ClientConfig.TrustBundleConfigMap
	if reference.Name == "" || reference.Key == "" {
		return fmt.Errorf("%w: runtime client trust bundle reference is required", ErrInvalidRuntime)
	}
	var configMap corev1.ConfigMap
	if err := live.Get(ctx, client.ObjectKey{Namespace: AgentsNamespace, Name: reference.Name}, &configMap); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: runtime trust bundle ConfigMap %s/%s not found", ErrInvalidRuntime, AgentsNamespace, reference.Name)
		}
		return fmt.Errorf("get runtime trust bundle: %w", err)
	}
	if configMap.Immutable == nil || !*configMap.Immutable {
		return fmt.Errorf("%w: runtime trust bundle ConfigMap must be immutable", ErrInvalidRuntime)
	}
	bundle, ok := configMap.Data[reference.Key]
	if !ok || len(bundle) == 0 || len(bundle) > maxTrustBundleBytes {
		return fmt.Errorf("%w: runtime trust bundle is missing or exceeds %d bytes", ErrInvalidRuntime, maxTrustBundleBytes)
	}
	remaining := []byte(bundle)
	certificates := 0
	for len(bytes.TrimSpace(remaining)) > 0 {
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return fmt.Errorf("%w: runtime trust bundle must contain only PEM certificates", ErrInvalidRuntime)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("%w: runtime trust bundle contains an invalid certificate: %w", ErrInvalidRuntime, err)
		}
		certificates++
		remaining = rest
	}
	if certificates == 0 {
		return fmt.Errorf("%w: runtime trust bundle must contain at least one certificate", ErrInvalidRuntime)
	}
	return nil
}

func ptrTo(value bool) *bool { return &value }

func tokenVolumeSource(audience string, defaultMode int32) corev1.VolumeSource {
	return corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: &defaultMode,
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: audience, ExpirationSeconds: ptrToInt64(gatewayTokenExpirationSeconds), Path: "token",
		}}},
	}}
}

func ptrToInt64(value int64) *int64 { return &value }

func requestsCapability(run *sprooziv1alpha1.AgentRun, capability sprooziv1alpha1.CapabilityKind) bool {
	return slices.Contains(run.Spec.Capabilities, capability)
}

// signInVolume is the sandbox volume of a runtime's sign-in.
const signInVolume = "sign-in"

// loginLabel marks every login claim.
const loginLabel = "sproozi.com/login"

// LoginNamespaceLabel records the namespace whose runtimes use a login claim.
// Claims made before logins were separated by namespace lack it (ADR 0084).
const LoginNamespaceLabel = "sproozi.com/login-namespace"

// LoginClaim names the claim in sproozi-agents of one of a runtime's named
// logins, <namespace>.sproozi-login-<harness>-<login> (ADRs 0049 and 0084).
// rt must be the AgentRuntime as read from the API server: its namespace,
// which no run, template or registration field can choose, is what keeps one
// namespace's logins from another's. Namespace names hold no dot, so no
// harness or login name can make another namespace's prefix.
func LoginClaim(rt *sprooziv1alpha1.AgentRuntime, login string) string {
	return signInPrefix(rt) + "sproozi-login-" + rt.Spec.ClientConfig.Harness + "-" + harness.LoginOrDefault(login)
}

// signInPrefix starts the name of every sign-in Secret and claim that rt may
// use in sproozi-agents (ADR 0084).
func signInPrefix(rt *sprooziv1alpha1.AgentRuntime) string {
	return rt.Namespace + "."
}

// ensureLoginClaim creates the claim of the Pod's login when it is missing.
// The claim outlives every run, so a later session of the login signs in with
// what an earlier one stored; an existing claim is used as it is. Admission
// answers a create before the API server sees that the claim exists, so a
// used-up quota or a LimitRange refuses it even then: after any failure the
// claim is read, and used if it is there. Only the controller writes in the
// sandbox namespace (ADR 0092).
func (p *PodSandboxClient) ensureLoginClaim(ctx context.Context, pod *corev1.Pod, rt *sprooziv1alpha1.AgentRuntime) error {
	i := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == signInVolume && v.PersistentVolumeClaim != nil
	})
	signIn := rt.Spec.ClientConfig.SignIn
	if i < 0 || signIn == nil || signIn.Claims == nil {
		return nil
	}
	claims := signIn.Claims
	mode := claims.AccessMode
	if mode == "" {
		mode = corev1.ReadWriteOnce
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace,
		Name:   pod.Spec.Volumes[i].PersistentVolumeClaim.ClaimName,
		Labels: map[string]string{"app.kubernetes.io/managed-by": "sproozi", loginLabel: "true", LoginNamespaceLabel: rt.Namespace}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{mode},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("16Mi")}}}}
	if claims.StorageClassName != "" {
		claim.Spec.StorageClassName = &claims.StorageClassName
	}
	err := p.c.Create(ctx, claim)
	switch {
	case err == nil, apierrors.IsAlreadyExists(err), p.hasLoginClaim(ctx, claim):
		return nil
	case isRefused(err):
		return fmt.Errorf("%w: the API server refused the login claim %s: %w", ErrInvalidRuntime, claim.Name, err)
	}
	return fmt.Errorf("create login claim %s: %w", claim.Name, err)
}

// hasLoginClaim reports whether the login already has the claim that wanted
// would create: one with the login's labels that is not being deleted. A read
// that fails, for want of permission included, finds none, so the caller
// reports why the create failed.
func (p *PodSandboxClient) hasLoginClaim(ctx context.Context, wanted *corev1.PersistentVolumeClaim) bool {
	var existing corev1.PersistentVolumeClaim
	if err := p.live.Get(ctx, client.ObjectKeyFromObject(wanted), &existing); err != nil {
		return false
	}
	return existing.DeletionTimestamp.IsZero() && existing.Labels[loginLabel] == "true" &&
		existing.Labels[LoginNamespaceLabel] == wanted.Labels[LoginNamespaceLabel]
}
