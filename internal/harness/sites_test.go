package harness

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// behaviourSites are the functions and declarations outside the registry that
// still branch on a managed kind, keyed "file: scope": behaviour that stays in
// code (ADR 0072). A new harness adds its case inside each of these scopes
// without editing this list, and TestEveryBehaviourSiteNamesEveryManagedKind
// fails until it has; a branch in any other scope fails
// TestNoHarnessFactOutsideTheRegistry.
var behaviourSites = map[string]string{
	"cmd/native-session/launch.go: nativeAdapters":           "the supervisor adapter of each managed kind",
	"internal/testutil/interrupted/interrupted.go: journals": "a conversation of each managed kind, for tests",
}

// literalScanRoots are the packages that implement the managed harnesses, where
// a string equal to a registry value is that value repeated. Elsewhere the same
// strings name other things, such as the gateway's own key variables or a
// profile's AGENTS.md.
var literalScanRoots = []string{"internal/harness", "cmd/native-session"}

// kindTypeName is the name of the managed kind type the scan looks for.
const kindTypeName = "NativeKind"

// harnessSite is one line the scan reports.
type harnessSite struct {
	scope string
	line  int
	text  string
	// kinds are the kind constants the branch names.
	kinds []string
}

// kindConstants names the constants a file declares with type NativeKind.
func kindConstants(f *ast.File) []string {
	var names []string
	for _, decl := range f.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			if t, ok := v.Type.(*ast.Ident); ok && t.Name == kindTypeName {
				for _, n := range v.Names {
					names = append(names, n.Name)
				}
			}
		}
	}
	return names
}

// kindValues maps each NativeKind constant a file declares to its value.
func kindValues(f *ast.File) map[string]string {
	values := map[string]string{}
	for _, decl := range f.Decls {
		g, ok := decl.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			if t, ok := v.Type.(*ast.Ident); !ok || t.Name != kindTypeName {
				continue
			}
			for i, n := range v.Names {
				if i < len(v.Values) {
					if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						values[n.Name], _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
	}
	return values
}

// declScope names a top-level declaration: a function, a method as
// Receiver.Name, or the variables or constants it declares.
func declScope(decl ast.Decl) string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil || len(d.Recv.List) == 0 {
			return d.Name.Name
		}
		t := d.Recv.List[0].Type
		if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		}
		if id, ok := t.(*ast.Ident); ok {
			return id.Name + "." + d.Name.Name
		}
		return d.Name.Name
	case *ast.GenDecl:
		var names []string
		for _, spec := range d.Specs {
			if v, ok := spec.(*ast.ValueSpec); ok {
				for _, n := range v.Names {
					names = append(names, n.Name)
				}
			}
		}
		return strings.Join(names, ",")
	}
	return ""
}

// kindBranches reports where f compares a value with a kind constant (== or
// !=), lists one as a case, uses one as a composite literal key or a map
// index, lists one in a []NativeKind literal, or converts a string literal to
// a NativeKind.
func kindBranches(fset *token.FileSet, f *ast.File, kinds []string) []harnessSite {
	kindName := func(e ast.Expr) string {
		for {
			p, ok := e.(*ast.ParenExpr)
			if !ok {
				break
			}
			e = p.X
		}
		var name string
		switch x := e.(type) {
		case *ast.Ident:
			name = x.Name
		case *ast.SelectorExpr:
			name = x.Sel.Name
		}
		if slices.Contains(kinds, name) {
			return name
		}
		return ""
	}
	isKind := func(e ast.Expr) bool { return kindName(e) != "" }
	named := func(exprs ...ast.Expr) []string {
		var names []string
		for _, e := range exprs {
			if name := kindName(e); name != "" {
				names = append(names, name)
			}
		}
		return names
	}
	var sites []harnessSite
	for _, decl := range f.Decls {
		scope := declScope(decl)
		ast.Inspect(decl, func(n ast.Node) bool {
			if hit, names := kindBranch(n, isKind, named); hit != nil {
				sites = append(sites, harnessSite{scope: scope, line: fset.Position(hit.Pos()).Line, kinds: names})
			}
			return true
		})
	}
	return sites
}

// isKindType reports that e names the NativeKind type.
func isKindType(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == kindTypeName
	case *ast.SelectorExpr:
		return x.Sel.Name == kindTypeName
	}
	return false
}

// kindBranch reports n when it is one of the forms kindBranches flags, with
// the kind constants it names.
func kindBranch(n ast.Node, isKind func(ast.Expr) bool, named func(...ast.Expr) []string) (ast.Node, []string) {
	switch x := n.(type) {
	case *ast.CompositeLit:
		if a, ok := x.Type.(*ast.ArrayType); ok && isKindType(a.Elt) && slices.ContainsFunc(x.Elts, isKind) {
			return x, named(x.Elts...)
		}
	case *ast.IndexExpr:
		if isKind(x.Index) {
			return x, named(x.Index)
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 && isKindType(x.Fun) {
			if lit, ok := x.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				return x, nil
			}
		}
	case *ast.BinaryExpr:
		if (x.Op == token.EQL || x.Op == token.NEQ) && (isKind(x.X) || isKind(x.Y)) {
			return x, named(x.X, x.Y)
		}
	case *ast.CaseClause:
		if slices.ContainsFunc(x.List, isKind) {
			return x, named(x.List...)
		}
	case *ast.KeyValueExpr:
		if isKind(x.Key) {
			return x, named(x.Key)
		}
	}
	return nil, nil
}

// registryValues are the registered values that harness code must read from
// the registry: credential variables, the token placeholder, instructions
// file, executable, sign-in file and MCP file name.
func registryValues() (exact, variables, files []string) {
	add := func(list *[]string, values ...string) {
		for _, v := range values {
			if v != "" && !slices.Contains(*list, v) {
				*list = append(*list, v)
			}
		}
	}
	for _, h := range registry {
		add(&exact, h.TokenPlaceholder, h.InstructionsFile, h.Executable, h.SignInFile)
		add(&variables, h.KeyEnv, h.TokenEnv)
		add(&files, h.MCP.File)
	}
	return exact, variables, files
}

// repeatedValues reports string literals in f that repeat a registry value:
// equal to one, a variable assignment such as "KEY=...", or a path ending in an
// MCP file name.
func repeatedValues(fset *token.FileSet, f *ast.File) []harnessSite {
	exact, variables, files := registryValues()
	var sites []harnessSite
	for _, decl := range f.Decls {
		scope := declScope(decl)
		ast.Inspect(decl, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if slices.Contains(exact, s) || slices.Contains(variables, s) ||
				slices.ContainsFunc(variables, func(v string) bool { return strings.HasPrefix(s, v+"=") }) ||
				slices.ContainsFunc(files, func(v string) bool { return s == v || strings.HasSuffix(s, "/"+v) }) {
				sites = append(sites, harnessSite{scope: scope, line: fset.Position(lit.Pos()).Line, text: s})
			}
			return true
		})
	}
	return sites
}

// goFiles parses the non-test, non-generated Go files under each root,
// relative to the repository, by repository path.
func goFiles(t *testing.T, fset *token.FileSet, roots ...string) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	for _, root := range roots {
		err := filepath.WalkDir("../../"+root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
				strings.HasPrefix(d.Name(), "zz_generated") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			files[strings.TrimPrefix(filepath.ToSlash(path), "../../")] = f
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// A tripwire for the common form of a per-harness fact kept outside the
// registry. It fails on code under internal, cmd and api that compares a
// value with a managed kind constant (== or !=, including parenthesised),
// lists one in a case, or keys a composite literal by one, outside the
// behaviour scopes in behaviourSites; and on a string literal in the harness
// and supervisor packages that repeats a registered credential variable,
// token placeholder, instructions file, executable, sign-in file or MCP file
// name. The kind constants are every constant of type NativeKind in this
// package, so a new harness's constant is covered once declared. Comments and
// other strings are not code and are ignored.
//
// It also flags a kind constant used as a map index, one listed in a
// []NativeKind literal, and a NativeKind conversion of a string literal, such
// as NativeKind("copilot").
//
// It does not catch: a comparison with a converted string, such as
// string(kind) == "copilot"; a local constant or variable aliasing a kind
// constant and compared later; a map keyed by kind that is built or indexed
// without a kind constant; a switch on DisplayName, NativeDirectory or another
// registry value; prefix or suffix checks on kind names; registry values
// repeated outside internal/harness and cmd/native-session; and files it does
// not read: _test.go files (and their helpers), zz_generated* files, and
// everything outside internal, cmd, api and test, including verifiers under
// hack/, which list harnesses by design.
func TestNoHarnessFactOutsideTheRegistry(t *testing.T) {
	fset := token.NewFileSet()
	var kinds []string
	for name, f := range goFiles(t, fset, "internal/harness") {
		if !strings.HasPrefix(name, "internal/harness/") || strings.Count(name, "/") != 2 {
			continue
		}
		kinds = append(kinds, kindConstants(f)...)
	}
	if len(kinds) == 0 {
		t.Fatal("found no NativeKind constants in internal/harness")
	}
	seen := map[string]bool{}
	for name, f := range goFiles(t, fset, "internal", "cmd", "api", "test") {
		for _, site := range kindBranches(fset, f, kinds) {
			key := name + ": " + site.scope
			seen[key] = true
			if _, ok := behaviourSites[key]; !ok {
				t.Errorf("%s:%d (%s) branches on a managed kind; read the fact from the harness's registry entry "+
					"in %s, adding a field if it has none (docs/contributing/add-a-harness.md). Only behaviour that stays "+
					"in code (ADR 0072) belongs in behaviourSites in internal/harness/sites_test.go",
					name, site.line, site.scope, registryFile)
			}
		}
	}
	for key := range behaviourSites {
		if !seen[key] {
			t.Errorf("%s no longer branches on a managed kind; remove it from behaviourSites", key)
		}
	}
	for name, f := range goFiles(t, fset, literalScanRoots...) {
		if name == registryFile {
			continue
		}
		for _, site := range repeatedValues(fset, f) {
			t.Errorf("%s:%d (%s) repeats the registry value %q; read it from the harness's entry in %s",
				name, site.line, site.scope, site.text, registryFile)
		}
	}
}

// harnessKinds reads the NativeKind constants internal/harness declares, by
// name, with their values.
func harnessKinds(t *testing.T, fset *token.FileSet) map[string]string {
	t.Helper()
	kinds := map[string]string{}
	for name, f := range goFiles(t, fset, "internal/harness") {
		if strings.HasPrefix(name, "internal/harness/") && strings.Count(name, "/") == 2 {
			maps.Copy(kinds, kindValues(f))
		}
	}
	return kinds
}

// Every scope still in behaviourSites names every managed kind, so a new
// harness cannot be silently absent from a switch or table that remains: a
// kind it does not name would take its default, or nothing. The kinds are
// the registry's managed tier; each needs a NativeKind constant in
// internal/harness for the scan to see it.
//
// While nativeAdapters is the only scope listed, this repeats
// TestEveryManagedKindHasAnAdapter (cmd/native-session); it is here for any
// scope added to behaviourSites later. It checks only that the scope names
// the kind's constant somewhere in a form the scan flags, such as a map
// index, not that the scope has a case for the kind that does the right
// thing.
func TestEveryBehaviourSiteNamesEveryManagedKind(t *testing.T) {
	fset := token.NewFileSet()
	constants := harnessKinds(t, fset)
	constantOf := map[NativeKind]string{}
	for name, value := range constants {
		constantOf[NativeKind(value)] = name
	}
	named := map[string]map[string]bool{}
	for name, f := range goFiles(t, fset, "internal", "cmd", "api", "test") {
		for _, site := range kindBranches(fset, f, slices.Collect(maps.Keys(constants))) {
			key := name + ": " + site.scope
			if _, ok := behaviourSites[key]; !ok {
				continue // TestNoHarnessFactOutsideTheRegistry reports it.
			}
			if named[key] == nil {
				named[key] = map[string]bool{}
			}
			for _, kind := range site.kinds {
				named[key][kind] = true
			}
		}
	}
	for _, kind := range ManagedKinds() {
		constant := constantOf[kind]
		if constant == "" {
			t.Errorf("managed harness %q has no NativeKind constant in internal/harness; declare one beside "+
				"NativeCodex in internal/harness/native_kind.go and use it in its registry entry", kind)
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(behaviourSites)) {
			if !named[key][constant] {
				t.Errorf("%s (%s) has no case for managed harness %q: name %s there "+
					"(docs/contributing/add-a-harness.md)", key, behaviourSites[key], kind, constant)
			}
		}
	}
}

// The scan flags the forms it claims to and nothing in comments or strings.
func TestHarnessSiteScanFlagsTheCommonForms(t *testing.T) {
	const harnessSource = `package harness
type NativeKind string
const (
	NativeCodex NativeKind = "codex"
	NativeAcme  NativeKind = "acme"
)
const notAKind = "copilot"
`
	fset := token.NewFileSet()
	h, err := parser.ParseFile(fset, "harness.go", harnessSource, 0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := kindConstants(h)
	if !slices.Equal(kinds, []string{"NativeCodex", "NativeAcme"}) {
		t.Fatalf("kind constants %v; want NativeCodex and NativeAcme", kinds)
	}
	for _, c := range []struct {
		name, body string
		branches   int
		literals   int
	}{
		{"a sixth kind compared with ==", `if k == harness.NativeAcme { return }`, 1, 0},
		{"!=", `if k != harness.NativeCodex { return }`, 1, 0},
		{"kind on the left", `if harness.NativeAcme == k { return }`, 1, 0},
		{"parenthesised", `if k == (harness.NativeAcme) { return }`, 1, 0},
		{"unqualified, inside the harness package", `if k == NativeAcme { return }`, 1, 0},
		{"second case value", `switch k { case "x", harness.NativeAcme: }`, 1, 0},
		{"map literal key", `_ = map[harness.NativeKind]int{harness.NativeAcme: 1}`, 1, 0},
		{"map index assignment", `m := map[harness.NativeKind]int{}; m[harness.NativeAcme] = 1`, 1, 0},
		{"kind list", `_ = slices.Contains([]harness.NativeKind{harness.NativeCodex, harness.NativeAcme}, k)`, 1, 0},
		{"kind list in its own package", `_ = []NativeKind{NativeAcme}`, 1, 0},
		{"kind from a string literal", `if k == harness.NativeKind("copilot") { return }`, 1, 0},
		{"kind from a string literal alone", `_ = harness.NativeKind("acme")`, 1, 0},
		{"converting a variable is not caught", `_ = harness.NativeKind(v)`, 0, 0},
		{"an empty kind list", `_ = []harness.NativeKind{}`, 0, 0},
		{"not caught: a local alias", `const c = harness.NativeAcme; _ = c`, 0, 0},
		{"block comment", `/* if k == harness.NativeCodex {} */`, 0, 0},
		{"line comment", `// k == harness.NativeAcme`, 0, 0},
		{"plain log string", `fmt.Println("codex: k == harness.NativeCodex")`, 0, 0},
		{"passing a kind is not a branch", `_ = harness.Managed(harness.NativeCodex)`, 0, 0},
		{"not caught: string conversion", `if string(k) == "copilot" { return }`, 0, 0},
		{"credential variable assignment", `_ = "COPILOT_GITHUB_TOKEN=" + v`, 0, 1},
		{"credential variable", `_ = os.Getenv("ANTHROPIC_API_KEY")`, 0, 1},
		{"MCP file path", `_ = "/tmp/sproozi-native/copilot-mcp.json"`, 0, 1},
		{"sign-in file", `_ = filepath.Join(home, ".credentials.json")`, 0, 1},
		{"another config.json path", `_ = "/etc/sproozi/native/config.json"`, 0, 0},
		{"an unrelated variable", `_ = "PATH=/usr/bin"`, 0, 0},
		{"an error naming a file", `_ = "copilot config.json exceeds its limit"`, 0, 0},
	} {
		src := fmt.Sprintf("package x\nfunc f(k harness.NativeKind, v string) {\n%s\n}\n", c.body)
		f, err := parser.ParseFile(fset, c.name+".go", src, parser.ParseComments)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := len(kindBranches(fset, f, kinds)); got != c.branches {
			t.Errorf("%s: %d branches; want %d", c.name, got, c.branches)
		}
		if got := len(repeatedValues(fset, f)); got != c.literals {
			t.Errorf("%s: %d repeated values; want %d", c.name, got, c.literals)
		}
	}
}
