package controller

import (
	"context"
	"errors"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
	"github.com/andrewmccall/sproozi/internal/session"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resolveSession applies trusted template registration before admission or
// provisioning. A nonnil result means the caller must return without launching.
func (r *AgentRunReconciler) resolveSession(ctx context.Context, run *api.AgentRun, template *api.AgentTemplate) (
	*registry.Record, *ctrl.Result, error,
) {
	record, err := registry.ResolveRun(ctx, r.Client, run, template)
	if err == nil {
		return record, nil, nil
	}
	if errors.Is(err, registry.ErrBindingPending) {
		return nil, &ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if errors.Is(err, registry.ErrSessionStopped) && record != nil {
		// A completed session stop is a normal end, not a binding conflict:
		// handleRunning waits for the sandbox to finish, then ends the run.
		return record, nil, nil
	}
	if errors.Is(err, registry.ErrExpired) {
		left, holdErr := r.savingLeft(ctx, run, record)
		if holdErr != nil {
			return nil, nil, holdErr
		}
		if left > 0 {
			return nil, &ctrl.Result{RequeueAfter: max(left, time.Second)}, nil
		}
	}
	phase, reason := api.AgentRunPhaseFailed, "SessionBindingRejected"
	message := "AgentRun does not match the session registration for managed AgentTemplate " + template.Name
	switch {
	case errors.Is(err, registry.ErrExpired):
		phase, reason = api.AgentRunPhaseTimedOut, "SessionDeadlineExceeded"
		message = "Execution for this AgentRun passed its deadline"
	case errors.Is(err, registry.ErrSessionCancelled):
		// An abort cancels the registration before it sets spec.cancel, so a
		// reconcile in between sees only the registration. The run was
		// cancelled, not rejected.
		phase, reason = api.AgentRunPhaseCancelled, "SessionCancelled"
		message = "Session for this AgentRun was cancelled"
	case errors.Is(err, registry.ErrGone):
		message = "Session registration for this AgentRun no longer exists"
	case !errors.Is(err, registry.ErrConflict):
		return nil, nil, err
	}
	result, transitionErr := r.transitionPhase(ctx, run, phase, reason, message)
	return nil, &result, transitionErr
}

// savingLeft is how much longer an expired run keeps its sandbox so the
// executor can save an interactive session's work, or zero when it ends now
// (ADR 0100). The run stays Running, so it still counts against its caps; the
// gateway refuses it from the deadline on. Both bounds run from the
// registration's deadline. What the sandbox does can only shorten them: an
// agent container not proven ended within AgentStopGrace, a Pod being deleted,
// or a helper that can no longer capture ends the hold.
func (r *AgentRunReconciler) savingLeft(ctx context.Context, run *api.AgentRun, record *registry.Record) (time.Duration, error) {
	if record == nil || record.Task != "" || run.Status.Phase != api.AgentRunPhaseRunning ||
		record.RunUID != string(run.UID) || record.Phase != registry.Active && record.Phase != registry.Stopping {
		return 0, nil
	}
	passed := time.Since(record.OriginalDeadline)
	if passed >= session.SaveGrace {
		return 0, nil
	}
	var pod corev1.Pod
	err := r.getConfirmed(ctx, client.ObjectKey{Namespace: k8sresources.AgentsNamespace, Name: k8sresources.RunName(run.UID)}, &pod)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	seen := sandboxpod.Observe(&pod)
	if string(pod.UID) != record.PodUID || seen.Deleting || !seen.Capture.Running {
		return 0, nil
	}
	if !seen.Agent.Ended() {
		return max(registry.AgentStopGrace-passed, 0), nil
	}
	return session.SaveGrace - passed, nil
}
