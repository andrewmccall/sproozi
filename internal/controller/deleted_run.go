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

package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	k8sresources "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
)

// ReleaseDeletedRun releases the sandbox objects named req, RunName of a run UID
// in sproozi-agents, when the run they were made for is gone: its cleanup
// finalizer was removed before the controller released them, or it was
// deleted while the controller was down. Owner references cannot reach
// across namespaces, so nothing else collects them.
//
// The run's name, namespace and UID come from the identity labels the
// controller wrote on the ServiceAccount, the Pod or the contract. Only a
// live NotFound for that run, or a run of that name with another UID, proves
// it gone; any other answer releases nothing. Release is ReconcileRelease's,
// so the Pod goes first, the NetworkPolicy stays until it is stopped, and
// the writer-fence finalizer is left to the remote executor.
func (r *AgentRunReconciler) ReleaseDeletedRun(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != k8sresources.AgentsNamespace {
		return ctrl.Result{}, nil
	}
	owner, err := r.sandboxOwner(ctx, req.Name)
	if owner == nil || err != nil {
		return ctrl.Result{}, err
	}
	if gone, err := r.runGone(ctx, owner); !gone || err != nil {
		return ctrl.Result{}, err
	}
	complete, err := r.ReconcileRelease(ctx, owner)
	if err != nil || !complete {
		// The Pod watch wakes this again when the Pod stops or goes.
		return ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("Released sandbox objects of deleted AgentRun",
		"namespace", owner.Namespace, "name", owner.Name, "uid", owner.UID)
	return ctrl.Result{}, nil
}

// sandboxOwner returns the run named by the identity labels of the sandbox
// object called name, as a run with only its name, namespace and UID, or nil
// when no ServiceAccount, Pod or contract of that name carries labels the
// controller wrote for the UID the name derives from. The ServiceAccount is
// created first and deleted last.
func (r *AgentRunReconciler) sandboxOwner(ctx context.Context, name string) (*sprooziv1alpha1.AgentRun, error) {
	for _, obj := range []client.Object{&corev1.ServiceAccount{}, &corev1.Pod{}, &corev1.ConfigMap{}} {
		err := r.getConfirmed(ctx, client.ObjectKey{Namespace: k8sresources.AgentsNamespace, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		labels := obj.GetLabels()
		uid := types.UID(labels[k8sresources.RunUIDLabel])
		if labels[k8sresources.ManagedByLabel] != k8sresources.ManagedByValue || uid == "" ||
			k8sresources.RunName(uid) != name || labels[k8sresources.RunLabel] == "" || labels[k8sresources.RunNamespaceLabel] == "" {
			continue
		}
		return &sprooziv1alpha1.AgentRun{ObjectMeta: metav1.ObjectMeta{
			Name: labels[k8sresources.RunLabel], Namespace: labels[k8sresources.RunNamespaceLabel], UID: uid,
		}}, nil
	}
	return nil, nil
}

// runGone reports whether owner's run no longer exists, read through the
// uncached APIReader: the cache can lag a run, and a cached NotFound would
// release a live run's sandbox. A run of the same name with another UID was
// deleted and created again.
func (r *AgentRunReconciler) runGone(ctx context.Context, owner *sprooziv1alpha1.AgentRun) (bool, error) {
	var run sprooziv1alpha1.AgentRun
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(owner), &run)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return run.UID != owner.UID, nil
}

// setupDeletedRunRelease registers ReleaseDeletedRun. Every source is an informer the
// manager already runs: the ServiceAccount informer's first list finds the
// objects of runs deleted while the controller was down, a run's delete
// event names its UID at once, and the events of a deleting Pod resume a
// release that waited for it to stop. The cache's periodic resync replays
// the ServiceAccounts. Other Pod events are left out: each reconcile reads
// the run live.
func (r *AgentRunReconciler) setupDeletedRunRelease(mgr ctrl.Manager, managed predicate.Predicate) error {
	deleting := predicate.NewPredicateFuncs(func(obj client.Object) bool { return !obj.GetDeletionTimestamp().IsZero() })
	runDeleted := handler.Funcs{
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: k8sresources.AgentsNamespace, Name: k8sresources.RunName(e.Object.GetUID()),
			}})
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("deleted-run-release").
		For(&corev1.ServiceAccount{}, builder.WithPredicates(managed)).
		Watches(&corev1.Pod{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(managed, deleting)).
		Watches(&sprooziv1alpha1.AgentRun{}, runDeleted).
		Complete(reconcile.Func(r.ReleaseDeletedRun))
}
