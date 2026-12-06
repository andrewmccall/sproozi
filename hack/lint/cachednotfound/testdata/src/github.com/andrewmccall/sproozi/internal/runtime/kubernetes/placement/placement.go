// Package placement runs with a client built by client.New, which reads the
// API server directly; it is outside the rule's scope.
package placement

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func absent(ctx context.Context, c client.Client, key client.ObjectKey, obj client.Object) bool {
	return apierrors.IsNotFound(c.Get(ctx, key, obj))
}
