// Package testsleep reports time.Sleep in tests.
//
// A test that sleeps for a fixed time bets that the code under test finishes
// within it. Under load (race shards, arm64, Windows) it does not, and the
// test fails at random: main-history class 11 lists nine fixes
// (58d05e88, a26c879c, 00b1ca47, ...), and CI lost 17 runs to timing flakes,
// TestSupervisorLifecycleRecord alone nine. A sleep that only paces a poll
// still waits on the wall clock and hides a real hang behind its loop bound.
//
// A statement that only receives from time.After is the same sleep and is
// reported too; a select case that does so bounds a wait for another case
// and is not.
//
// Inside a function literal passed to synctest.Test, time.Sleep advances the
// bubble's fake clock once every goroutine in it is durably blocked, so it is
// deterministic and allowed. The check is lexical: a helper that sleeps on
// behalf of a bubble is reported, so pass the sleep in from the literal.
//
// No package is exempt. The live acceptance suite and hack/verify poll real
// clusters and processes too, and wait.PollUntilContextTimeout or
// testutil.Eventually say what they wait for; product code, and helpers
// outside _test.go files such as internal/testutil, are not tests.
package testsleep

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

const (
	fix     = "wait for the condition (a channel, or a testutil helper) or run the test in synctest.Test"
	message = "time.Sleep in a test waits on the wall clock and flakes under load; " + fix
	// A receive from time.After on its own is time.Sleep by another name.
	afterMessage = "<-time.After on its own in a test is time.Sleep: it waits on the wall clock and " +
		"flakes under load; " + fix
)

// Analyzer reports time.Sleep, and a statement that only receives from
// time.After, in _test.go files outside synctest.Test.
var Analyzer = &analysis.Analyzer{
	Name:     "testsleep",
	Doc:      "reports time.Sleep in tests outside synctest.Test; wait for the condition or use synctest",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	in := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	nodes := []ast.Node{(*ast.SelectorExpr)(nil), (*ast.ExprStmt)(nil)}
	in.WithStack(nodes, func(n ast.Node, push bool, stack []ast.Node) bool {
		if !push || !strings.HasSuffix(pass.Fset.File(n.Pos()).Name(), "_test.go") {
			return true
		}
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if isTimeFunc(pass, n.Sel, "Sleep") && !inBubble(pass, stack) {
				pass.Reportf(n.Pos(), message)
			}
		case *ast.ExprStmt:
			// A select case that receives from time.After bounds a wait for
			// another case; only a statement on its own is a sleep.
			if clause, ok := stack[len(stack)-2].(*ast.CommClause); ok && clause.Comm == n {
				return true
			}
			if afterReceive(pass, n) && !inBubble(pass, stack) {
				pass.Reportf(n.Pos(), afterMessage)
			}
		}
		return true
	})
	return nil, nil
}

// afterReceive reports whether stmt is <-time.After(d) on its own.
func afterReceive(pass *analysis.Pass, stmt *ast.ExprStmt) bool {
	recv, ok := ast.Unparen(stmt.X).(*ast.UnaryExpr)
	if !ok || recv.Op != token.ARROW {
		return false
	}
	call, ok := ast.Unparen(recv.X).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	return ok && isTimeFunc(pass, sel.Sel, "After")
}

func isTimeFunc(pass *analysis.Pass, id *ast.Ident, name string) bool {
	fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "time" && fn.Name() == name
}

// inBubble reports whether the innermost node of stack lies, lexically, in a
// function literal passed to synctest.Test.
func inBubble(pass *analysis.Pass, stack []ast.Node) bool {
	for i := len(stack) - 1; i > 0; i-- {
		lit, ok := stack[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		call, ok := stack[i-1].(*ast.CallExpr)
		if !ok || !isArg(call, lit) {
			continue
		}
		if fn, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func); ok &&
			fn.Pkg() != nil && fn.Pkg().Path() == "testing/synctest" && fn.Name() == "Test" {
			return true
		}
	}
	return false
}

func isArg(call *ast.CallExpr, lit *ast.FuncLit) bool {
	for _, arg := range call.Args {
		if arg == lit {
			return true
		}
	}
	return false
}
