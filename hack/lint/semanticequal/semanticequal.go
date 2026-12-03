// Package semanticequal reports reflect.DeepEqual on values that hold
// Kubernetes API types.
//
// reflect.DeepEqual compares resource.Quantity's lazily cached string and
// metav1.Time's location, so equal API values compare unequal: in 04508deb
// the controller rejected its own sandbox Pod and runs timed out after
// their Pod had completed. equality.Semantic.DeepEqual compares them by value.
package semanticequal

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

const message = "reflect.DeepEqual compares %s structurally, so equal values can differ; " +
	"use equality.Semantic.DeepEqual from k8s.io/apimachinery/pkg/api/equality"

// Analyzer reports reflect.DeepEqual calls whose arguments can hold a type
// that equality.Semantic compares by value.
var Analyzer = &analysis.Analyzer{
	Name:     "semanticequal",
	Doc:      "reports reflect.DeepEqual on values holding types equality.Semantic compares by value",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// semantic lists the types equality.Semantic registers an equality function
// for (k8s.io/apimachinery/pkg/api/equality, semantic.go); reflect.DeepEqual
// agrees with it on every other type.
var semantic = map[string]bool{
	"k8s.io/apimachinery/pkg/api/resource.Quantity":  true,
	"k8s.io/apimachinery/pkg/apis/meta/v1.Time":      true,
	"k8s.io/apimachinery/pkg/apis/meta/v1.MicroTime": true,
	"k8s.io/apimachinery/pkg/apis/meta/v1.FieldsV1":  true,
	"k8s.io/apimachinery/pkg/labels.Selector":        true,
	"k8s.io/apimachinery/pkg/fields.Selector":        true,
}

func run(pass *analysis.Pass) (any, error) {
	in := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	in.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		fn, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "reflect" || fn.Name() != "DeepEqual" {
			return
		}
		for _, arg := range call.Args {
			if t := pass.TypesInfo.TypeOf(arg); t != nil {
				if named := holdsSemanticType(t, map[types.Type]bool{}); named != "" {
					pass.Reportf(call.Pos(), message, named)
					return
				}
			}
		}
	})
	return nil, nil
}

// holdsSemanticType returns the first type in semantic reachable from t, or "".
func holdsSemanticType(t types.Type, seen map[types.Type]bool) string {
	if seen[t] {
		return ""
	}
	seen[t] = true
	if named, ok := t.(*types.Named); ok {
		if obj := named.Obj(); obj.Pkg() != nil && semantic[obj.Pkg().Path()+"."+obj.Name()] {
			return obj.Pkg().Name() + "." + obj.Name()
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holdsSemanticType(u.Elem(), seen)
	case *types.Slice:
		return holdsSemanticType(u.Elem(), seen)
	case *types.Array:
		return holdsSemanticType(u.Elem(), seen)
	case *types.Map:
		if name := holdsSemanticType(u.Key(), seen); name != "" {
			return name
		}
		return holdsSemanticType(u.Elem(), seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if name := holdsSemanticType(u.Field(i).Type(), seen); name != "" {
				return name
			}
		}
	}
	return ""
}
