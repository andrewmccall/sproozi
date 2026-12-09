package kubernetes

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// Every SandboxStatus constant must appear in AllSandboxStatuses, because the
// controller's status table test iterates that list.
func TestAllSandboxStatusesListsEveryConstant(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "sandbox.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []SandboxStatus
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			if ident, ok := value.Type.(*ast.Ident); !ok || ident.Name != "SandboxStatus" {
				continue
			}
			for _, v := range value.Values {
				if lit, ok := v.(*ast.BasicLit); ok {
					declared = append(declared, SandboxStatus(lit.Value[1:len(lit.Value)-1]))
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no SandboxStatus constants in sandbox.go")
	}
	for _, status := range declared {
		if !slices.Contains(AllSandboxStatuses, status) {
			t.Errorf("SandboxStatus %q is declared but missing from AllSandboxStatuses: add it, then add its row to sandboxStatusEnds in internal/controller/sandbox_status_table_test.go", status)
		}
	}
	if len(AllSandboxStatuses) != len(declared) {
		t.Errorf("AllSandboxStatuses has %d entries for %d declared constants", len(AllSandboxStatuses), len(declared))
	}
}
