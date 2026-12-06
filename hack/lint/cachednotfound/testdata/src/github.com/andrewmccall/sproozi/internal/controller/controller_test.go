package controller

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Tests drive fakes; they are not checked.
func testOnly(ctx context.Context, c client.Client, key client.ObjectKey, obj client.Object) bool {
	return apierrors.IsNotFound(c.Get(ctx, key, obj))
}
