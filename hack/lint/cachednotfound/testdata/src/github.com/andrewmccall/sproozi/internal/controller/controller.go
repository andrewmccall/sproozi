package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Reconciler struct {
	client.Client
	APIReader client.Reader
}

type sandbox struct {
	c    client.Client
	live client.Reader
	w    client.WithWatch
}

// The shape 2f7922a0 fixed: a cached NotFound ends the run.
func (s *sandbox) status(ctx context.Context, key client.ObjectKey, obj client.Object) (string, error) {
	if err := s.c.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) { // want `NotFound from the cached client may be cache lag; confirm absence with the uncached APIReader before acting on it`
			return "absent", nil
		}
		return "", err
	}
	return "present", nil
}

// The fix: a live read confirms the cached NotFound.
func (s *sandbox) confirmed(ctx context.Context, key client.ObjectKey, obj client.Object) (string, error) {
	err := s.c.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		err = s.live.Get(ctx, key, obj)
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "absent", nil
		}
		return "", err
	}
	return "present", nil
}

// Reads through the uncached reader alone are trusted.
func (s *sandbox) liveOnly(ctx context.Context, key client.ObjectKey, obj client.Object) bool {
	return apierrors.IsNotFound(s.live.Get(ctx, key, obj))
}

// The embedded client, a client.Client subtype and a negated check are cached
// reads too.
func (r *Reconciler) resolve(ctx context.Context, key client.ObjectKey, obj client.Object, list client.ObjectList, s *sandbox) error {
	if err := r.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) { // want `NotFound from the cached client`
			return nil
		}
	}
	err := s.w.List(ctx, list)
	if err != nil && !apierrors.IsNotFound(err) { // want `NotFound from the cached client`
		return err
	}
	var direct = apierrors.IsNotFound(r.Client.Get(ctx, key, obj)) // want `NotFound from the cached client`
	_ = direct
	if err := r.Get(ctx, key, obj); err != nil {
		return client.IgnoreNotFound(err) // want `NotFound from the cached client`
	}
	// An error from anything but a Get or List is not a cached read.
	err = r.Delete(ctx, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	err = r.APIReader.Get(ctx, key, obj)
	return client.IgnoreNotFound(err)
}

// Ending a reconcile on a cached NotFound takes no action; the cache that
// lagged enqueues the object again when it catches up.
func (r *Reconciler) Reconcile(ctx context.Context, key client.ObjectKey, obj client.Object) (ctrl.Result, error) {
	if err := r.Get(ctx, key, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	f := func() error {
		if err := r.Get(ctx, key, obj); err != nil {
			return client.IgnoreNotFound(err) // want `NotFound from the cached client`
		}
		return nil
	}
	return ctrl.Result{}, f()
}
