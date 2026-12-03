// Package privatetemp reports testing's TempDir.
//
// On Windows the test runner's elevated account owns what t.TempDir creates,
// so privatefs refuses it as not owner-private and a test that passes on
// macOS and Linux fails only on Windows CI (13962115 and earlier).
// testutil.PrivateDir makes an owner-private directory on every platform.
package privatetemp

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

const message = "t.TempDir() is owned by the runner's elevated account on Windows, where privatefs refuses it; " +
	"use testutil.PrivateDir(t)"

// Analyzer reports calls to testing's TempDir.
var Analyzer = &analysis.Analyzer{
	Name:     "privatetemp",
	Doc:      "reports t.TempDir(); use testutil.PrivateDir(t), which is owner-private on every platform",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// exempt holds the packages, and those below them, that create directories
// that are deliberately not private: privatefs and its test helpers, and the
// testutil helpers built on it.
var exempt = []string{"/internal/privatefs", "/internal/testutil"}

func run(pass *analysis.Pass) (any, error) {
	path := strings.TrimSuffix(pass.Pkg.Path(), "_test") + "/"
	for _, dir := range exempt {
		if strings.Contains(path, dir+"/") {
			return nil, nil
		}
	}
	in := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	in.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if fn, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func); ok &&
			fn.Pkg() != nil && fn.Pkg().Path() == "testing" && fn.Name() == "TempDir" {
			pass.Reportf(call.Pos(), message)
		}
	})
	return nil, nil
}
