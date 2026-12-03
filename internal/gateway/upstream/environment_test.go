package upstream

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every environment read in this package names one of the proxy variables
// by its constant, and each of them is read. cmd/gateway counts
// Environment as read on this test's word, and the local installation
// reference names each.
func TestEveryProxyVariableIsReadByName(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	constants := map[string]string{"HTTPSProxyEnv": HTTPSProxyEnv, "httpsProxyLower": httpsProxyLower,
		"HTTPProxyEnv": HTTPProxyEnv, "httpProxyLower": httpProxyLower, "NoProxyEnv": NoProxyEnv,
		"noProxyLower": noProxyLower, "requestMethodEnv": requestMethodEnv}
	read := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !slices.Contains([]string{"Getenv", "LookupEnv", "Environ"}, sel.Sel.Name) {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
				return true
			}
			where := fset.Position(call.Pos())
			if sel.Sel.Name == "Environ" || len(call.Args) != 1 {
				t.Errorf("%s: reads the environment other than by name", where)
				return true
			}
			// lookup passes its parameters on; its callers name the constants.
			if id, ok := call.Args[0].(*ast.Ident); ok && (id.Name == "upper" || id.Name == "lower") {
				return true
			}
			id, ok := call.Args[0].(*ast.Ident)
			if !ok || constants[id.Name] == "" {
				t.Errorf("%s: reads a variable that is not one of the proxy constants", where)
				return true
			}
			read[constants[id.Name]] = true
			return true
		})
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if id, isIdent := callName(call, ok); isIdent && id == "lookup" && len(call.Args) == 2 {
				for _, arg := range call.Args {
					if a, ok := arg.(*ast.Ident); ok && constants[a.Name] != "" {
						read[constants[a.Name]] = true
					}
				}
			}
			return true
		})
	}
	for _, value := range constants {
		if !read[value] {
			t.Errorf("%s is never read", value)
		}
	}
	page, err := os.ReadFile("../../../docs/reference/local-installation.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range Environment {
		if !strings.Contains(string(page), "`"+name+"`") {
			t.Errorf("docs/reference/local-installation.md does not name %s", name)
		}
	}
}

func callName(call *ast.CallExpr, ok bool) (string, bool) {
	if !ok {
		return "", false
	}
	id, isIdent := call.Fun.(*ast.Ident)
	if !isIdent {
		return "", false
	}
	return id.Name, true
}
