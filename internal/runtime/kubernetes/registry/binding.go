package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
	"github.com/andrewmccall/sproozi/internal/session"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManagedTemplateAnnotation is set only on an administrator-owned template.
// A Run annotation cannot opt an execution out of required registration.
const ManagedTemplateAnnotation = "sessions.sproozi.com/managed"

// AgentStopGrace is how long after the deadline the agent container may take to
// be seen ended. Its supervisor ends it at the deadline; one that has not ended
// by then loses the rest of session.SaveGrace.
const AgentStopGrace = 30 * time.Second

// HelperDeadline is when a visit's checkpoint helper ends by itself.
func (r Registration) HelperDeadline() deadline.Deadline {
	return session.SaveBy(r.OriginalDeadline, r.Task)
}

var ErrBindingPending = errors.New("session registration awaits exact Run binding")

func InstructionsDigest(instructions string) string {
	sum := sha256.Sum256([]byte(instructions))
	return hex.EncodeToString(sum[:])
}

// ResolveRun reads trusted registration for managed templates. A nil record
// means an ordinary template, never a missing managed record. The service alone
// writes records in the Run namespace; checkpoints and Run metadata cannot grant
// this binding. Fresh policy evaluation remains the controller's responsibility.
// ErrExpired and ErrSessionStopped come with the record, which grants nothing.
func ResolveRun(ctx context.Context, kube client.Client, run *api.AgentRun, template *api.AgentTemplate) (*Record, error) {
	managed := template.Annotations[ManagedTemplateAnnotation]
	if managed == "" {
		return nil, nil
	}
	if managed != enabledValue || template.Namespace != run.Namespace || template.Name != run.Spec.TemplateRef.Name {
		return nil, ErrConflict
	}
	var cm corev1.ConfigMap
	if err := kube.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: NameForRun(run.Name)}, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrGone
		}
		return nil, err
	}
	record, err := read(&cm)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if record.IntendedRunName != run.Name || record.TemplateName != template.Name ||
		record.InstructionDigest != InstructionsDigest(template.Spec.Instructions) {
		return nil, ErrConflict
	}
	// A stop this run completed is final, whenever the controller observes it:
	// its checkpoint and finalized usage are recorded, so it ends as stopped
	// rather than timed out. Every caller still refuses ErrSessionStopped.
	stopped := record.Phase == Stopped && record.RunUID == string(run.UID)
	if !stopped && deadline.At(record.OriginalDeadline).Passed(time.Now()) {
		return &record, ErrExpired
	}
	if record.Phase == Creating && record.RunUID == "" {
		return nil, ErrBindingPending
	}
	// A registration cancelled before any run was bound to it was cancelled
	// for the run of its intended name, whichever reconcile sees it first.
	if record.Phase == Cancelled && (record.RunUID == string(run.UID) || record.RunUID == "") {
		return nil, ErrSessionCancelled
	}
	if record.RunUID != string(run.UID) || record.Phase == Cancelled {
		return nil, ErrConflict
	}
	if record.Phase == Stopped {
		return &record, ErrSessionStopped
	}
	if len(record.Ceilings) != len(run.Spec.Capabilities) {
		return nil, ErrConflict
	}
	for capability := range record.Ceilings {
		if !slices.Contains(run.Spec.Capabilities, capability) {
			return nil, ErrConflict
		}
	}
	return &record, nil
}

// EffectiveDeadline never extends the session deadline after queueing, restore,
// or a policy change. Ordinary Runs retain their current StartedAt calculation.
// It is none when the policy sets no maxExecutionDuration and no session
// deadline applies.
func EffectiveDeadline(run *api.AgentRun, policy *api.AgentPolicy, record *Record) deadline.Deadline {
	var fromPolicy, fromSession deadline.Deadline
	if run.Status.StartedAt != nil && policy.Spec.MaxExecutionDuration.Duration > 0 {
		fromPolicy = deadline.At(run.Status.StartedAt.Add(policy.Spec.MaxExecutionDuration.Duration))
	}
	if record != nil {
		fromSession = deadline.At(record.OriginalDeadline)
	}
	// The earlier of the two wins; an absent deadline never wins.
	return deadline.Earliest(fromPolicy, fromSession)
}

// AdmittedPolicyChanged reports whether an Admitted or Running run's template
// now names a policy other than the one recorded at its admission. The run
// still counts against the old policy's cap, so the controller fails it and
// the gateway denies it rather than apply the new policy's permissions.
func AdmittedPolicyChanged(run *api.AgentRun, template *api.AgentTemplate) bool {
	if run.Status.Phase != api.AgentRunPhaseAdmitted && run.Status.Phase != api.AgentRunPhaseRunning {
		return false
	}
	return run.Status.PolicyName != "" && run.Status.PolicyName != template.Spec.PolicyRef.Name
}

// PolicyChangedMessage explains an AdmittedPolicyChanged run to its submitter.
func PolicyChangedMessage(run *api.AgentRun, template *api.AgentTemplate) string {
	return fmt.Sprintf("AgentTemplate %s now references AgentPolicy %s, but this run was admitted under AgentPolicy %s; submit a new run",
		template.Name, template.Spec.PolicyRef.Name, run.Status.PolicyName)
}

// RequireActive verifies the exact live worker container in addition to the
// retained activation record. A Running capture sidecar cannot authorize an
// already terminated native container. Callers also verify live policy and Run.
func RequireActive(ctx context.Context, kube client.Client, run *api.AgentRun, record *Record, agentNamespace string) error {
	if record == nil {
		return nil
	}
	if record.Phase != Active || record.RunUID != string(run.UID) || deadline.At(record.OriginalDeadline).Passed(time.Now()) ||
		run.Status.Identity.SandboxName == "" || record.PodUID == "" {
		return ErrConflict
	}
	var pod corev1.Pod
	if err := kube.Get(ctx, client.ObjectKey{Namespace: agentNamespace, Name: run.Status.Identity.SandboxName}, &pod); err != nil {
		return err
	}
	observed := sandboxpod.Observe(&pod)
	if string(pod.UID) != record.PodUID || observed.Deleting || observed.Phase != corev1.PodRunning ||
		pod.Spec.ServiceAccountName != run.Status.Identity.ServiceAccountName || pod.Labels["sproozi.com/agentrun-uid"] != record.RunUID {
		return ErrConflict
	}
	if !observed.Agent.Running {
		return fmt.Errorf("session native container is not running")
	}
	return nil
}

// Remote reports whether the run's active registration can have remote
// control, and whether it is switched on (ADR 0098). It fails closed.
func Remote(ctx context.Context, kube client.Client, namespace, runName, runUID string) (offered, on bool) {
	record, active := activeRun(ctx, kube, namespace, runName, runUID)
	offered = active && record.RemoteName != ""
	return offered, offered && record.Remote
}

// Permitted reports whether the run's active registration has permission. It
// fails closed.
func Permitted(ctx context.Context, kube client.Client, namespace, runName, runUID string, permission harness.Permission) bool {
	record, active := activeRun(ctx, kube, namespace, runName, runUID)
	return active && slices.Contains(record.Permissions, permission)
}

// activeRun reads the run's registration, if that is active.
func activeRun(ctx context.Context, kube client.Client, namespace, runName, runUID string) (Record, bool) {
	var cm corev1.ConfigMap
	if err := kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: NameForRun(runName)}, &cm); err != nil {
		return Record{}, false
	}
	record, err := read(&cm)
	return record, err == nil && record.Phase == Active && record.IntendedRunName == runName &&
		record.RunUID == runUID && !deadline.At(record.OriginalDeadline).Passed(time.Now())
}
