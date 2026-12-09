package v1

import "k8s.io/apimachinery/pkg/api/resource"

type EmptyDirVolumeSource struct{ SizeLimit *resource.Quantity }

type Volume struct {
	Name     string
	EmptyDir *EmptyDirVolumeSource
}

// Named holds no type equality.Semantic treats specially.
type Named struct{ Name string }
