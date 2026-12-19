package upstream

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// repositoryRoot is the module root, from this package's directory.
const repositoryRoot = "../../.."

// ownTree is this package and its test support, the one place outgoing
// clients are built.
const ownTree = "internal/gateway/upstream"

// gatewayEntries are the gateways' entry packages: every package of this
// module they import, directly or not, is scanned.
var gatewayEntries = []string{"cmd/gateway", "internal/session/home"}

// scannedTrees are scanned whole, whether the gateways import them or not.
var scannedTrees = []string{"cmd/gateway", "internal/session/home", "internal/gateway", "internal/endpoints",
	"internal/proxytransport", "internal/modelauth"}

// neverImported are packages the gateways must not import: the sandbox side,
// whose connections go to the gateway and must never be built here.
var neverImported = []string{"internal/nativeproxy", "cmd/native-session"}

// Forms the allow-list names more than once.
const (
	formClientset        = "k8s.io/client-go/kubernetes.NewForConfig"
	formRuntimeClient    = "sigs.k8s.io/controller-runtime/pkg/client.New"
	formDialerLiteral    = "net.Dialer literal"
	formClientLiteral    = "net/http.Client literal"
	formTransportLiteral = "net/http.Transport literal"
	nameDial             = "Dial"
)

// outgoingSites are the scanned scopes that may still build a client, set a
// proxy or dial function, or dial without this package, keyed "file:
// scope", with how many of each form the scope holds and why. Any other
// form, another one of a listed form, or a listed form that is gone fails
// TestOutgoingClientsAreBuiltOnlyHere, so swapping one listed form for an
// unlisted one in the same scope fails too.
var outgoingSites = map[string]struct {
	forms  map[string]int
	reason string
}{
	// The local service's own listener and control socket: never an upstream.
	"internal/session/home/certificates.go: certificates.selfCheck": {map[string]int{
		formDialerLiteral: 1, "crypto/tls.DialWithDialer": 1,
	}, "H6: a raw TLS dial to the gateway's own listener on a local address, to check the certificate it serves"},
	"internal/session/home/control_unix.go: listenControl": {map[string]int{"net.DialTimeout": 1},
		"a dial to the service's own control socket, to tell a stale socket from a live service"},
	"internal/session/home/control_unix.go: dialControl": {map[string]int{formDialerLiteral: 1},
		"the CLI's dial to the service's own control socket"},
	// Not gateway clients: the administrator's sign-in, run by the user.
	"internal/modelauth/login.go: Login": {map[string]int{formClientLiteral: 1},
		"the administrator's ChatGPT sign-in (cmd/chatgpt-login, sproozi init --chatgpt), run by the user, " +
			"not the gateway; it follows the environment as the user's other tools do"},
	"internal/modelauth/login.go: CheckModel": {map[string]int{formClientLiteral: 1},
		"the administrator sign-in helper's model check (cmd/chatgpt-login), run by the user, not the gateway"},
	// A deliberate exception: clients that speak to a remote executor's
	// cluster with the user's own kubeconfig. The CLI and the local service
	// process (internal/session/home service.go, executors.go) both use them.
	// They carry the user's kubeconfig credentials, not a gateway-held one,
	// and follow kubeconfig and environment conventions as kubectl does,
	// HTTPS_PROXY included.
	"internal/session/remote/tunnel.go: portForwarder": {map[string]int{
		"k8s.io/client-go/transport/spdy.RoundTripperFor": 1, formClientLiteral: 1,
	}, "the port-forward to a cluster executor, built by client-go from the user's kubeconfig"},
	"internal/session/remote/discover.go: openCluster": {map[string]int{
		formClientset: 1,
	}, "discovery of cluster executors, built by client-go from the user's kubeconfig"},
	"internal/session/remote/discover.go: cluster.connection": {map[string]int{"Dial key in a literal": 1},
		"the cluster executor connection's dial: the kubeconfig port-forward to the executor's Service"},
	"internal/session/profile/client.go: Connect": {map[string]int{
		formTransportLiteral: 1, formClientLiteral: 2, "assignment to .DialContext": 1,
	}, "the cluster executor client: a transport whose only dial is the kubeconfig port-forward above, " +
		"with the executor's own token and roots"},
	// Test support.
	"internal/gateway/routetest/routetest.go: Client": {map[string]int{formClientLiteral: 1},
		"test support imported only by tests; its client answers every request in process and never dials"},
}

// outgoingSite is one place a file builds a client, a transport or a
// connection without this package.
type outgoingSite struct {
	scope string
	line  int
	form  string
}

// netHTTP and the other import paths name the packages whose clients,
// transports and dials the scan looks for.
const (
	netHTTP          = "net/http"
	clientGoREST     = "k8s.io/client-go/rest"
	clientGoSPDY     = "k8s.io/client-go/transport/spdy"
	controllerClient = "sigs.k8s.io/controller-runtime/pkg/client"
	controllerCache  = "sigs.k8s.io/controller-runtime/pkg/cache"
	controllerRoot   = "sigs.k8s.io/controller-runtime"
	controllerMgr    = "sigs.k8s.io/controller-runtime/pkg/manager"
)

// constructorNew is the name of controller-runtime's client, cache and
// manager constructors.
const constructorNew = "New"

// builtTypes are the types whose composite literal or new() builds an
// outgoing client, transport or dialer.
var builtTypes = map[string][]string{
	netHTTP:                  {"Transport", "Client"},
	"net":                    {"Dialer"},
	"crypto/tls":             {"Dialer"},
	"net/http/httputil":      {"ReverseProxy"},
	"golang.org/x/net/http2": {"Transport"},
}

// usedNames are the package-level names whose use sends or builds without
// this package: the default client and transport, the helpers that use
// them, the proxy functions, client-go's and controller-runtime's builders,
// and raw dials.
var usedNames = map[string][]string{
	netHTTP: {"DefaultTransport", "DefaultClient", "Get", "Head", "Post", "PostForm",
		"ProxyFromEnvironment", "ProxyURL"},
	"net":                             {nameDial, "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix"},
	"crypto/tls":                      {nameDial, "DialWithDialer"},
	"net/http/httputil":               {"NewSingleHostReverseProxy"},
	clientGoREST:                      {"HTTPClientFor", "RESTClientFor", "UnversionedRESTClientFor", "TransportFor"},
	clientGoSPDY:                      {"RoundTripperFor"},
	controllerClient:                  {constructorNew, "NewWithWatch"},
	controllerCache:                   {constructorNew},
	controllerRoot:                    {"NewManager"},
	controllerMgr:                     {constructorNew},
	"golang.org/x/net/http/httpproxy": {"FromEnvironment"},
	"golang.org/x/net/proxy":          {"FromEnvironment"},
}

// clientsetBuilder reports whether name in a client-go package builds a
// clientset with its own HTTP client: kubernetes.NewForConfig and every
// typed client's. NewForConfigAndClient uses the client it is given.
func clientsetBuilder(importPath, name string) bool {
	return strings.HasPrefix(importPath, "k8s.io/client-go/") && strings.HasPrefix(name, "NewForConfig") &&
		name != "NewForConfigAndClient"
}

// givenHTTPClient reports whether a call passes an options literal with an
// HTTPClient key, as controller-runtime's client.New and cache.New accept:
// given one, they build none of their own.
func givenHTTPClient(call *ast.CallExpr) bool {
	for _, arg := range call.Args {
		if unary, ok := arg.(*ast.UnaryExpr); ok {
			arg = unary.X
		}
		literal, ok := arg.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for _, element := range literal.Elts {
			if kv, ok := element.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "HTTPClient" && notNil(kv.Value) {
					return true
				}
			}
		}
	}
	return false
}

// packageName is the name an unaliased import of p binds: its last element
// without a gopkg.in style ".vN" suffix or hyphens.
func packageName(p string) string {
	last := path.Base(p)
	if i := strings.Index(last, ".v"); i > 0 {
		last = last[:i]
	}
	return strings.ReplaceAll(last, "-", "")
}

// importNames maps the names f binds to the import paths it imports.
func importNames(f *ast.File) map[string]string {
	names := map[string]string{}
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := packageName(p)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = p
	}
	return names
}

// routingFields are the transport and dialer fields that choose where a
// connection goes. Outside this package only nil may be set on them.
var routingFields = []string{"Proxy", "DialContext", nameDial, "DialTLS", "DialTLSContext"}

// notNil reports whether e is anything but the identifier nil.
func notNil(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return !ok || id.Name != "nil" || id.Obj != nil
}

// routingKeys reports each routingFields key of a composite literal given
// a value other than nil.
func routingKeys(x *ast.CompositeLit, add func(ast.Node, string)) {
	for _, element := range x.Elts {
		kv, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && slices.Contains(routingFields, key.Name) && notNil(kv.Value) {
			add(kv, key.Name+" key in a literal")
		}
	}
}

// routingAssignments reports each assignment of a value other than nil to a
// routingFields field.
func routingAssignments(x *ast.AssignStmt, add func(ast.Node, string)) {
	for i, lhs := range x.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok || !slices.Contains(routingFields, sel.Sel.Name) {
			continue
		}
		if len(x.Rhs) != len(x.Lhs) || notNil(x.Rhs[i]) {
			add(x, "assignment to ."+sel.Sel.Name)
		}
	}
}

// findOutgoing reports where f builds an outgoing client, transport or
// connection: a composite literal, new() or value declaration of a
// builtTypes type, a use of a usedNames name, a client-go clientset builder,
// or a non-nil value given to a routingFields field.
func findOutgoing(fset *token.FileSet, f *ast.File) []outgoingSite {
	imports := importNames(f)
	// qualified resolves pkg.Name to its import path when pkg is an import,
	// not a local identifier that shadows one.
	qualified := func(e ast.Expr) (string, string, bool) {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return "", "", false
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Obj != nil {
			return "", "", false
		}
		p, ok := imports[id.Name]
		return p, sel.Sel.Name, ok
	}
	built := func(e ast.Expr) string {
		if p, name, ok := qualified(e); ok && slices.Contains(builtTypes[p], name) {
			return p + "." + name
		}
		return ""
	}
	var sites []outgoingSite
	// exempt are the selectors of calls that are given an HTTP client.
	exempt := map[ast.Expr]bool{}
	for _, decl := range f.Decls {
		scope := scopeOf(decl)
		add := func(n ast.Node, form string) {
			sites = append(sites, outgoingSite{scope: scope, line: fset.Position(n.Pos()).Line, form: form})
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if t := built(x.Type); t != "" {
					add(x, t+" literal")
				}
				routingKeys(x, add)
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && id.Obj == nil && len(x.Args) == 1 {
					if t := built(x.Args[0]); t != "" {
						add(x, "new("+t+")")
					}
				}
				if givenHTTPClient(x) {
					exempt[x.Fun] = true
				}
			case *ast.SelectorExpr:
				if p, name, ok := qualified(x); ok && !exempt[x] &&
					(slices.Contains(usedNames[p], name) || clientsetBuilder(p, name)) {
					add(x, p+"."+name)
				}
			case *ast.AssignStmt:
				routingAssignments(x, add)
			case *ast.ValueSpec:
				// var c http.Client is a client on http.DefaultTransport.
				if t := built(x.Type); t != "" {
					add(x, t+" value")
				}
			case *ast.StructType:
				for _, field := range x.Fields.List {
					if t := built(field.Type); t != "" {
						add(field, t+" value")
					}
				}
			}
			return true
		})
	}
	return sites
}

// scopeOf names a top-level declaration: a function, a method as
// Receiver.Name, or "package scope" for a variable or other declaration.
func scopeOf(decl ast.Decl) string {
	d, ok := decl.(*ast.FuncDecl)
	if !ok {
		return "package scope"
	}
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	t := d.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if index, ok := t.(*ast.IndexExpr); ok {
		t = index.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

// modulePath reads the module's path from go.mod.
func modulePath(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		if rest, ok := strings.CutPrefix(scanner.Text(), "module "); ok {
			return strings.TrimSpace(rest)
		}
	}
	t.Fatal("go.mod names no module")
	return ""
}

// sourceFiles parses dir's non-test Go files, for every platform: build
// constraints are not applied, so a file for another operating system is
// scanned too.
func sourceFiles(t *testing.T, fset *token.FileSet, dir string) map[string]*ast.File {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repositoryRoot, dir))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(repositoryRoot, dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[path.Join(dir, name)] = f
	}
	return files
}

// scannedPackages are the module directories the guard scans: every
// package the gateway entries import from this module, and every package
// under scannedTrees, except ownTree.
func scannedPackages(t *testing.T, fset *token.FileSet) map[string]map[string]*ast.File {
	t.Helper()
	module := modulePath(t)
	packages := map[string]map[string]*ast.File{}
	var visit func(dir string)
	visit = func(dir string) {
		if _, seen := packages[dir]; seen {
			return
		}
		packages[dir] = sourceFiles(t, fset, dir)
		for _, f := range packages[dir] {
			for _, p := range importNames(f) {
				if rest, ok := strings.CutPrefix(p, module+"/"); ok {
					visit(rest)
				}
			}
		}
	}
	for _, entry := range gatewayEntries {
		visit(entry)
	}
	for _, tree := range scannedTrees {
		err := filepath.WalkDir(filepath.Join(repositoryRoot, tree), func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(repositoryRoot, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			visit(rel)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for dir := range packages {
		if dir == ownTree || strings.HasPrefix(dir, ownTree+"/") {
			delete(packages, dir)
		}
	}
	return packages
}

// foundSite is one finding of findOutgoing in a scanned file.
type foundSite struct {
	file string
	outgoingSite
}

// siteProblems compares the findings with allowed, per scope and per form:
// a form in an unlisted scope, a form a listed scope does not list, and a
// listed form whose count differs are each a problem.
func siteProblems(found []foundSite, allowed map[string]map[string]int) []string {
	var problems []string
	counts := map[string]map[string]int{}
	for _, s := range found {
		key := s.file + ": " + s.scope
		forms, listed := allowed[key]
		if _, formListed := forms[s.form]; !listed || !formListed {
			problems = append(problems, fmt.Sprintf("%s:%d builds %s outside internal/gateway/upstream; build it "+
				"with upstream.NewTransport, upstream.NewClient or upstream.NewKubernetesClient, or list the form "+
				"under its scope in outgoingSites with the reason it must stay", s.file, s.line, s.form))
		}
		if counts[key] == nil {
			counts[key] = map[string]int{}
		}
		counts[key][s.form]++
	}
	for _, key := range slices.Sorted(maps.Keys(allowed)) {
		for _, form := range slices.Sorted(maps.Keys(allowed[key])) {
			if got, want := counts[key][form], allowed[key][form]; got != want {
				problems = append(problems, fmt.Sprintf("%s holds %d of %s; outgoingSites lists %d", key, got, form, want))
			}
		}
	}
	return problems
}

// TestOutgoingClientsAreBuiltOnlyHere fails when gateway code builds an
// outgoing HTTP client, transport or connection anywhere but this package,
// outside outgoingSites. It scans the non-test files of every package the
// gateways (cmd/gateway, internal/session/home) import from this module,
// for every platform, and of every package under scannedTrees.
//
// The scan reads syntax, not types, so it does not see:
//   - a type alias or a named type of http.Transport or http.Client, or a
//     generic new(T) or var v T instantiated with one;
//   - a dot import, or an unaliased import whose package name differs from
//     its path's last element (other than a ".vN" suffix or hyphens);
//   - a composite literal whose type is left out, as an element of a slice
//     or map literal;
//   - tls.Client or tls.Server over a connection made elsewhere;
//   - client-go's discovery clients, transport.New and other builders not in
//     usedNames, and oauth2 or OIDC clients, which build their own;
//   - a library that falls back to its own or Go's default client when given
//     none: an MCP SDK transport without HTTPClient, gorilla websocket's
//     default dialer;
//   - a client copied by value (c := *client) or a transport cloned from one
//     this package built, then changed through a field this scan does not
//     name;
//   - a connection made through reflection, cgo or another process.
func TestOutgoingClientsAreBuiltOnlyHere(t *testing.T) {
	fset := token.NewFileSet()
	packages := scannedPackages(t, fset)
	for _, dir := range neverImported {
		if _, imported := packages[dir]; imported {
			t.Errorf("the gateways import %s, the sandbox side, which must stay out of their closure", dir)
		}
	}
	var found []foundSite
	for _, dir := range slices.Sorted(maps.Keys(packages)) {
		files := packages[dir]
		for _, file := range slices.Sorted(maps.Keys(files)) {
			for _, s := range findOutgoing(fset, files[file]) {
				found = append(found, foundSite{file: file, outgoingSite: s})
			}
		}
	}
	allowed := map[string]map[string]int{}
	for key, site := range outgoingSites {
		allowed[key] = site.forms
	}
	for _, problem := range siteProblems(found, allowed) {
		t.Error(problem)
	}
}

// TestSiteProblemsCountEachForm checks the allow-list per form: swapping a
// listed builder for a client on http.DefaultTransport in the same function
// keeps the function's count of forms but still fails.
func TestSiteProblemsCountEachForm(t *testing.T) {
	allowed := map[string]map[string]int{"cmd/gateway/main.go: main": {
		formClientset: 1, formRuntimeClient: 1}}
	site := func(form string) foundSite {
		return foundSite{file: "cmd/gateway/main.go", outgoingSite: outgoingSite{scope: "main", line: 1, form: form}}
	}
	if problems := siteProblems([]foundSite{site(formClientset),
		site(formRuntimeClient)}, allowed); len(problems) != 0 {
		t.Fatalf("the listed forms fail: %v", problems)
	}
	swapped := siteProblems([]foundSite{site(formClientset),
		site("net/http.Client literal")}, allowed)
	want := []string{"net/http.Client literal outside", "holds 0 of sigs.k8s.io/controller-runtime/pkg/client.New"}
	if len(swapped) != len(want) {
		t.Fatalf("the swap gave %d problems, want %d: %v", len(swapped), len(want), swapped)
	}
	for i, problem := range swapped {
		if !strings.Contains(problem, want[i]) {
			t.Errorf("problem %d = %q, want it to name %q", i, problem, want[i])
		}
	}
}

// TestOutgoingDetectorsFindEachForm runs the guard's detector on small
// sources, one per form it claims to catch, so a form the scan misses shows
// here rather than in review.
func TestOutgoingDetectorsFindEachForm(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		want      []string
	}{
		{"transport literal", `import "net/http"
func f() any { return &http.Transport{} }`, []string{"net/http.Transport literal"}},
		{"client literal", `import "net/http"
func f() any { return &http.Client{} }`, []string{"net/http.Client literal"}},
		{"client value literal", `import "net/http"
var c = http.Client{Timeout: 1}`, []string{"net/http.Client literal"}},
		{"new transport", `import "net/http"
func f() any { return new(http.Transport) }`, []string{"new(net/http.Transport)"}},
		{"new client", `import "net/http"
func f() any { return new(http.Client) }`, []string{"new(net/http.Client)"}},
		{"default transport clone", `import "net/http"
func f() any { return http.DefaultTransport.(*http.Transport).Clone() }`, []string{"net/http.DefaultTransport"}},
		{"default client", `import "net/http"
func f(r *http.Request) { http.DefaultClient.Do(r) }`, []string{"net/http.DefaultClient"}},
		{"get helper", `import "net/http"
func f() { http.Get("https://example.com") }`, []string{"net/http.Get"}},
		{"post form helper", `import "net/http"
func f() { http.PostForm("https://example.com", nil) }`, []string{"net/http.PostForm"}},
		{"proxy from environment", `import "net/http"
var p = http.ProxyFromEnvironment`, []string{"net/http.ProxyFromEnvironment"}},
		{"aliased import", `import web "net/http"
func f() any { return &web.Transport{} }`, []string{"net/http.Transport literal"}},
		{"rest client", `import "k8s.io/client-go/rest"
func f(c *rest.Config) { rest.HTTPClientFor(c) }`, []string{"k8s.io/client-go/rest.HTTPClientFor"}},
		{"typed clientset", `import authentication "k8s.io/client-go/kubernetes"
func f(c any) { authentication.NewForConfig(c) }`, []string{formClientset}},
		{"controller-runtime client", `import "sigs.k8s.io/controller-runtime/pkg/client"
func f(c any) { client.New(c, client.Options{}) }`, []string{formRuntimeClient}},
		{"raw tls dial", `import "crypto/tls"
func f() { tls.Dial("tcp", "example.com:443", nil) }`, []string{"crypto/tls.Dial"}},
		{"dialer literal", `import "net"
var d = &net.Dialer{}`, []string{"net.Dialer literal"}},
		{"reverse proxy", `import "net/http/httputil"
var p = &httputil.ReverseProxy{}`, []string{"net/http/httputil.ReverseProxy literal"}},
		{"zero client variable", `import "net/http"
func f(r *http.Request) { var c http.Client; c.Do(r) }`, []string{"net/http.Client value"}},
		{"zero transport field", `import "net/http"
type s struct{ t http.Transport }`, []string{"net/http.Transport value"}},
		{"embedded client", `import "net/http"
type s struct{ http.Client }`, []string{"net/http.Client value"}},
		{"zero dialer variable", `import "net"
var d net.Dialer`, []string{"net.Dialer value"}},
		{"proxy assignment", `import "net/http"
func f(t *http.Transport) { t.Proxy = http.ProxyURL(nil) }`, []string{"assignment to .Proxy", "net/http.ProxyURL"}},
		{"proxy cleared", `import "net/http"
func f(t *http.Transport) { t.Proxy = nil }`, nil},
		{"dial assignment", `func f(t *T) { t.DialContext = dial }`, []string{"assignment to .DialContext"}},
		{"dial tls assignment", `func f(t *T) { t.DialTLSContext, t.Dial = a, b }`,
			[]string{"assignment to .DialTLSContext", "assignment to .Dial"}},
		{"proxy key in a literal", `import "k8s.io/client-go/rest"
var c = rest.Config{Proxy: p}`, []string{"Proxy key in a literal"}},
		{"nil proxy key in a literal", `import "k8s.io/client-go/rest"
var c = rest.Config{Proxy: nil}`, nil},
		{"httpproxy from the environment", `import "golang.org/x/net/http/httpproxy"
var c = httpproxy.FromEnvironment()`, []string{"golang.org/x/net/http/httpproxy.FromEnvironment"}},
		{"x/net proxy from the environment", `import "golang.org/x/net/proxy"
var d = proxy.FromEnvironment()`, []string{"golang.org/x/net/proxy.FromEnvironment"}},
		{"pointer field", `import "net/http"
type s struct{ c *http.Client; t *http.Transport }`, nil},
		{"controller-runtime client given an HTTP client", `import "sigs.k8s.io/controller-runtime/pkg/client"
func f(c, h any) { client.New(c, client.Options{HTTPClient: h}) }`, nil},
		{"cache given an HTTP client", `import "sigs.k8s.io/controller-runtime/pkg/cache"
func f(c, h any) { cache.New(c, &cache.Options{HTTPClient: h}) }`, nil},
		{"controller-runtime client given a nil HTTP client", `import "sigs.k8s.io/controller-runtime/pkg/client"
func f(c any) { client.New(c, client.Options{HTTPClient: nil}) }`, []string{formRuntimeClient}},
		{"clientset given an HTTP client", `import "k8s.io/client-go/kubernetes"
func f(c, h any) { kubernetes.NewForConfigAndClient(c, h) }`, nil},
		{"type in a signature", `import "net/http"
func f(c *http.Client, t *http.Transport) http.RoundTripper { return t }`, nil},
		{"local name shadows the import", `import "net/http"
func f(r *http.Request) { http := struct{ DefaultClient int }{}; _ = http.DefaultClient }`, nil},
		{"method of a built transport", `import "net/http"
func f(t *http.Transport) any { return t.Clone() }`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "snippet.go", "package snippet\n"+tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range findOutgoing(fset, f) {
				got = append(got, s.form)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("findOutgoing = %v, want %v", got, tc.want)
			}
		})
	}
}
