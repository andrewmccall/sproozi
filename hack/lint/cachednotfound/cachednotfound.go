// Package cachednotfound reports a NotFound from the manager's cached client
// taken as proof that an object is absent.
//
// The informer cache can lag an object that was just created, so a cached
// Get can report NotFound for an object the API server holds. In 2f7922a0 the
// controller failed a run because a cached read had not yet seen the sandbox
// Pod it had just created (TestAgentRunIdentityProvisioned failed in CI).
// The fix confirms a cached NotFound with a read through the manager's
// uncached API reader before acting on it.
//
// The rule runs only in the packages that hold the controller manager's
// cached client; elsewhere a client.Client is built with client.New and
// reads the API server directly.
package cachednotfound

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

const message = "NotFound from the cached client may be cache lag; " +
	"confirm absence with the uncached APIReader before acting on it"

// Analyzer reports apierrors.IsNotFound and client.IgnoreNotFound on an error
// from a Get or List through a client.Client, unless a read through an
// uncached client.Reader confirms it.
var Analyzer = &analysis.Analyzer{
	Name: "cachednotfound",
	Doc: "reports NotFound from the manager's cached client taken as absence; " +
		"confirm it with the uncached APIReader",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

const (
	clientPkg    = "sigs.k8s.io/controller-runtime/pkg/client"
	reconcilePkg = "sigs.k8s.io/controller-runtime/pkg/reconcile"
	errorsPkg    = "k8s.io/apimachinery/pkg/api/errors"
)

// scoped holds the packages, not those below them, that read through the
// controller manager's cached client (cmd/main.go). The gateway's authority
// cache is left out: its live and cached clients are both client.Client, and
// a NotFound there denies a request, which fails closed.
var scoped = []string{"/internal/controller", "/internal/runtime/kubernetes"}

func inScope(path string) bool {
	for _, suffix := range scoped {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

func run(pass *analysis.Pass) (any, error) {
	if !inScope(pass.Pkg.Path()) {
		return nil, nil
	}
	clientIface := lookupClient(pass.Pkg)
	if clientIface == nil {
		return nil, nil
	}
	c := checker{pass: pass, client: clientIface}
	in := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	in.Preorder([]ast.Node{(*ast.FuncDecl)(nil)}, func(n ast.Node) {
		fn := n.(*ast.FuncDecl)
		if fn.Body == nil || strings.HasSuffix(pass.Fset.Position(fn.Pos()).Filename, "_test.go") {
			return
		}
		c.function(fn)
	})
	return nil, nil
}

// lookupClient finds controller-runtime's client.Client among the package's
// transitive imports, or nil when the package cannot reach it.
func lookupClient(pkg *types.Package) *types.Interface {
	seen := map[*types.Package]bool{}
	var walk func(*types.Package) *types.Interface
	walk = func(p *types.Package) *types.Interface {
		if seen[p] {
			return nil
		}
		seen[p] = true
		if p.Path() == clientPkg {
			if obj, ok := p.Scope().Lookup("Client").(*types.TypeName); ok {
				if iface, ok := obj.Type().Underlying().(*types.Interface); ok {
					return iface
				}
			}
			return nil
		}
		for _, imp := range p.Imports() {
			if iface := walk(imp); iface != nil {
				return iface
			}
		}
		return nil
	}
	return walk(pkg)
}

type checker struct {
	pass   *analysis.Pass
	client *types.Interface
}

// read is the kind of call that last assigned an error variable.
type read int

const (
	other read = iota
	cached
	live
)

type assignment struct {
	pos  token.Pos
	kind read
}

// function reports the cached NotFound checks in one function, nested
// function literals included.
func (c checker) function(fn *ast.FuncDecl) {
	assigned := map[types.Object][]assignment{}
	record := func(lhs ast.Expr, rhs ast.Expr, pos token.Pos) {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			return
		}
		obj := c.pass.TypesInfo.ObjectOf(id)
		if obj == nil {
			return
		}
		kind := other
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
			kind = c.classify(call)
		}
		assigned[obj] = append(assigned[obj], assignment{pos: pos, kind: kind})
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == len(s.Rhs) {
				for i := range s.Lhs {
					record(s.Lhs[i], s.Rhs[i], s.Pos())
				}
			} else {
				for _, lhs := range s.Lhs {
					record(lhs, nil, s.Pos())
				}
			}
		case *ast.ValueSpec:
			for i, name := range s.Names {
				var rhs ast.Expr
				if len(s.Values) == len(s.Names) {
					rhs = s.Values[i]
				}
				record(name, rhs, s.Pos())
			}
		}
		return true
	})

	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		ignore := isFunc(c.pass, call, clientPkg, "IgnoreNotFound")
		if !ignore && !isFunc(c.pass, call, errorsPkg, "IsNotFound") {
			return true
		}
		if c.source(call.Args[0], call.Pos(), assigned) != cached {
			return true
		}
		if ignore && c.endsReconcile(fn, stack) {
			return true
		}
		if !ignore && c.confirmedInBranch(stack) {
			return true
		}
		c.pass.Reportf(call.Pos(), message)
		return true
	})
}

// source returns the kind of read that produced err as seen at pos: the read
// itself, or the latest earlier assignment to the variable.
func (c checker) source(err ast.Expr, pos token.Pos, assigned map[types.Object][]assignment) read {
	switch e := ast.Unparen(err).(type) {
	case *ast.CallExpr:
		return c.classify(e)
	case *ast.Ident:
		obj := c.pass.TypesInfo.ObjectOf(e)
		kind, latest := other, token.NoPos
		for _, a := range assigned[obj] {
			if a.pos < pos && a.pos > latest {
				kind, latest = a.kind, a.pos
			}
		}
		return kind
	}
	return other
}

// classify reports whether call is a Get or List through a client.Client
// (the manager's cached client) or through a narrower client.Reader (the
// uncached API reader).
func (c checker) classify(call *ast.CallExpr) read {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Get" && sel.Sel.Name != "List") {
		return other
	}
	fn, ok := typeutil.Callee(c.pass.TypesInfo, call).(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != clientPkg {
		return other
	}
	recv := c.receiver(sel)
	if recv == nil {
		return other
	}
	if types.Implements(recv, c.client) {
		return cached
	}
	return live
}

// receiver returns the type whose method set the selector picks Get or List
// from, following embedded fields: for r.Get on a reconciler that embeds
// client.Client, it is client.Client.
func (c checker) receiver(sel *ast.SelectorExpr) types.Type {
	selection := c.pass.TypesInfo.Selections[sel]
	if selection == nil {
		return nil
	}
	t := selection.Recv()
	index := selection.Index()
	for _, i := range index[:len(index)-1] {
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		s, ok := t.Underlying().(*types.Struct)
		if !ok {
			return nil
		}
		t = s.Field(i).Type()
	}
	return t
}

// confirmedInBranch reports whether the innermost if statement whose
// condition holds the check reads through the uncached reader in its body.
func (c checker) confirmedInBranch(stack []ast.Node) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		ifStmt, ok := stack[i].(*ast.IfStmt)
		if !ok {
			continue
		}
		if stack[i+1] != ifStmt.Cond {
			return false
		}
		confirmed := false
		ast.Inspect(ifStmt.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && c.classify(call) == live {
				confirmed = true
			}
			return !confirmed
		})
		return confirmed
	}
	return false
}

// endsReconcile reports whether the IgnoreNotFound call is the error a
// reconcile returns: `return ctrl.Result{}, client.IgnoreNotFound(err)`
// takes no action on the absence, and the cache that lagged enqueues the
// object again when it catches up.
func (c checker) endsReconcile(fn *ast.FuncDecl, stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	ret, ok := stack[len(stack)-2].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 || ret.Results[1] != stack[len(stack)-1] {
		return false
	}
	// The return must belong to fn, not to a function literal inside it.
	for _, n := range stack[:len(stack)-2] {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
	}
	obj, ok := c.pass.TypesInfo.Defs[fn.Name].(*types.Func)
	if !ok {
		return false
	}
	results := obj.Type().(*types.Signature).Results()
	if results.Len() != 2 {
		return false
	}
	named, ok := types.Unalias(results.At(0).Type()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == reconcilePkg && named.Obj().Name() == "Result"
}

func isFunc(pass *analysis.Pass, call *ast.CallExpr, pkg, name string) bool {
	fn, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && fn.Name() == name
}
