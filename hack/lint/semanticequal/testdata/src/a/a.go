package a

import (
	"reflect"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// receipt is a local type that embeds an API value.
type receipt struct{ Size resource.Quantity }

func compare(a, b []v1.Volume, x, y *v1.Volume, r, s receipt, m map[string]v1.Volume, p, q []string, n, o v1.Named) bool {
	return reflect.DeepEqual(a, b) && // want `reflect.DeepEqual compares resource.Quantity structurally`
		reflect.DeepEqual(x, y) && // want `resource.Quantity`
		reflect.DeepEqual(r, s) && // want `resource.Quantity`
		reflect.DeepEqual(m, nil) && // want `resource.Quantity`
		reflect.DeepEqual(p, q) && // plain values stay allowed
		reflect.DeepEqual(n, o) // API types without a quantity or time stay allowed
}
