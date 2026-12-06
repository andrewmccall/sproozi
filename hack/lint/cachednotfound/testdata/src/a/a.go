// Package a is outside the packages that hold the manager's cached client.
package a

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func absent(ctx context.Context, c client.Client, key client.ObjectKey, obj client.Object) bool {
	return apierrors.IsNotFound(c.Get(ctx, key, obj))
}
