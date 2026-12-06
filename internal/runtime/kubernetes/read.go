package kubernetes

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetConfirmingAbsence reads key through the cached client and, when the
// cache reports it absent, again through live, which must read the API server
// directly. The informer cache can lag an object just created, so only live's
// NotFound proves the object absent.
func GetConfirmingAbsence(ctx context.Context, cached client.Client, live client.Reader, key client.ObjectKey, obj client.Object) error {
	err := cached.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		err = live.Get(ctx, key, obj)
	}
	return err
}
