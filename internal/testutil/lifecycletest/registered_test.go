package lifecycletest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// table is a lifecycle table found in the module's code.
type table struct {
	file, name string
	// state and event are the names of its state and event types.
	state, event string
	// mentions is every identifier its literal, and the package-level
	// variables that literal names, mention.
	mentions map[string]bool
}

// pkg is one directory's Go code.
type pkg struct {
	dir           string
	source, tests []*ast.File
	files         map[*ast.File]string
	structs       map[string]*ast.StructType
	named         map[string]bool // types the package declares
	vars          map[string]ast.Expr
	constants     map[string][]string // type name → constants of that type
	checked       map[string]bool     // identifiers passed to lifecycletest.Check
}

// moduleRoot is the directory of the module's go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's directory")
		}
		dir = parent
	}
}

// packages parses every directory of the module's own Go code: not
// testdata, hidden directories or nested modules.
func packages(t *testing.T, root string) []*pkg {
	t.Helper()
	fset := token.NewFileSet()
	byDir := map[string]*pkg{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" ||
				name == "third_party") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); path != root && err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		p := byDir[dir]
		if p == nil {
			p = &pkg{dir: dir, files: map[*ast.File]string{}, structs: map[string]*ast.StructType{}, named: map[string]bool{},
				vars: map[string]ast.Expr{}, constants: map[string][]string{}, checked: map[string]bool{}}
			byDir[dir] = p
		}
		rel, _ := filepath.Rel(root, path)
		p.files[file] = filepath.ToSlash(rel)
		if strings.HasSuffix(path, "_test.go") {
			p.tests = append(p.tests, file)
		} else {
			p.source = append(p.source, file)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out []*pkg
	for _, p := range byDir {
		p.index()
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *pkg) int { return strings.Compare(a.dir, b.dir) })
	return out
}

// index records the package's struct types, package-level variables and
// typed constants, and what its tests pass to lifecycletest.Check.
func (p *pkg) index() {
	for _, file := range p.source {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			typ := ""
			for _, spec := range gen.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					p.named[spec.Name.Name] = true
					if st, ok := spec.Type.(*ast.StructType); ok {
						p.structs[spec.Name.Name] = st
					}
				case *ast.ValueSpec:
					if gen.Tok == token.VAR {
						for i, name := range spec.Names {
							switch {
							case i < len(spec.Values):
								p.vars[name.Name] = spec.Values[i]
							case spec.Type != nil:
								p.vars[name.Name] = spec.Type
							}
						}
						continue
					}
					switch {
					case spec.Type != nil:
						typ = types.ExprString(spec.Type)
					case len(spec.Values) > 0:
						typ = ""
						if call, ok := spec.Values[0].(*ast.CallExpr); ok {
							if fun, ok := call.Fun.(*ast.Ident); ok {
								typ = fun.Name
							}
						}
					}
					if typ != "" {
						for _, name := range spec.Names {
							p.constants[typ] = append(p.constants[typ], name.Name)
						}
					}
				}
			}
		}
	}
	for _, file := range p.tests {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isCheck(call.Fun) {
				return true
			}
			for _, arg := range call.Args {
				ast.Inspect(arg, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						p.checked[id.Name] = true
					}
					return true
				})
			}
			return true
		})
	}
}

// isCheck reports a call of lifecycletest.Check, or Check from this package.
func isCheck(fun ast.Expr) bool {
	switch fun := fun.(type) {
	case *ast.IndexListExpr:
		return isCheck(fun.X)
	case *ast.IndexExpr:
		return isCheck(fun.X)
	case *ast.SelectorExpr:
		x, ok := fun.X.(*ast.Ident)
		return ok && x.Name == "lifecycletest" && fun.Sel.Name == "Check"
	}
	return false
}

// selfMap reports a map[S]S and its S.
func selfMap(expr ast.Expr) (string, bool) {
	m, ok := expr.(*ast.MapType)
	if !ok {
		return "", false
	}
	key := types.ExprString(m.Key)
	return key, key == types.ExprString(m.Value)
}

// tables finds the package's lifecycle tables by their shape: a
// package-level map[E]map[S]S, or a map[E]R whose struct R has a map[S]S
// field, where E and S are types the package declares.
func (p *pkg) tables() []table {
	var out []table
	for _, file := range p.source {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					typ := vs.Type
					var lit *ast.CompositeLit
					if i < len(vs.Values) {
						lit, _ = vs.Values[i].(*ast.CompositeLit)
						if typ == nil && lit != nil {
							typ = lit.Type
						}
					}
					m, ok := typ.(*ast.MapType)
					if !ok {
						continue
					}
					state, ok := selfMap(m.Value)
					if row, isIdent := m.Value.(*ast.Ident); !ok && isIdent && p.structs[row.Name] != nil {
						for _, field := range p.structs[row.Name].Fields.List {
							if s, isSelf := selfMap(field.Type); isSelf {
								state, ok = s, true
							}
						}
					}
					// A table's states and events are its package's own types.
					if !ok || !p.named[state] || !p.named[types.ExprString(m.Key)] {
						continue
					}
					tb := table{file: p.files[file], name: name.Name, state: state, event: types.ExprString(m.Key),
						mentions: map[string]bool{}}
					if lit != nil {
						p.mention(lit, tb.mentions, map[string]bool{name.Name: true})
					}
					out = append(out, tb)
				}
			}
		}
	}
	return out
}

// mention adds every identifier in expr to into, following package-level
// variables it names.
func (p *pkg) mention(expr ast.Expr, into, seen map[string]bool) {
	ast.Inspect(expr, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		into[id.Name] = true
		if v, ok := p.vars[id.Name]; ok && !seen[id.Name] {
			seen[id.Name] = true
			p.mention(v, into, seen)
		}
		return true
	})
}

// ADR 0058: every lifecycle table in the module is passed to
// lifecycletest.Check by a test in its own package, and every constant of
// its state and event types appears in it, so a new table, a new state or a
// new event cannot skip the checks.
func TestEveryLifecycleTableIsChecked(t *testing.T) {
	root := moduleRoot(t)
	found := 0
	for _, p := range packages(t, root) {
		for _, tb := range p.tables() {
			found++
			if !p.checked[tb.name] {
				t.Errorf("%s: lifecycle table %s is not checked; pass it to lifecycletest.Check in a test of its "+
					"package (ADR 0058)", tb.file, tb.name)
			}
			for _, kind := range []struct{ what, typ string }{{"state", tb.state}, {"event", tb.event}} {
				for _, c := range p.constants[kind.typ] {
					if !tb.mentions[c] {
						t.Errorf("%s: %s %s (%s) does not appear in lifecycle table %s; give it its moves "+
							"(ADR 0058)", tb.file, kind.what, c, kind.typ, tb.name)
					}
				}
			}
		}
	}
	// The module's tables: the execution journal, the Docker placement and
	// grant, the Kubernetes registration, the supervisor, the certificate
	// rotation, the ChatGPT refresh and the model call. Fewer means the
	// search stopped finding them.
	if found < 8 {
		t.Fatalf("found %d lifecycle tables, want at least 8: the search no longer recognises them", found)
	}
}
