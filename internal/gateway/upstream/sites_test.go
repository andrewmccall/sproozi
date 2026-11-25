package upstream

import (
	"bufio"
	"bytes"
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

// outgoingSites are the scanned scopes that may still build a client or
// dial without this package, keyed "file: scope", with how many such forms
// each holds and why. Any other form, or another one inside a listed scope,
// fails TestOutgoingClientsAreBuiltOnlyHere, and so does an entry that
// matches nothing.
var outgoingSites = map[string]struct {
	count  int
	reason string
}{
	// The Kubernetes gateway's control-plane clients (K7-K9). client-go
	// builds them from ctrl.GetConfig, and they use the proxy environment
	// variables through client-go's default. Moving them here is a later
	// slice of docs/impl/2026-11-25-gateway-proxy/design.md (3.6, slice 5).
	"cmd/gateway/main.go: main": {2, "K7 TokenReview clientset (authentication.NewForConfig) and K8 " +
		"controller-runtime client (client.New), built by client-go from the gateway's rest.Config"},
	"cmd/gateway/main.go: startAuthorityCache": {2, "K9 authority watch cache (cache.New) and its " +
		"read-through client (client.New), built by client-go from the gateway's rest.Config"},
	// The local service's own listener and control socket: never an upstream.
	"internal/session/home/certificates.go: certificates.selfCheck": {2, "H6: a raw TLS dial to the " +
		"gateway's own listener on a local address, to check the certificate it serves"},
	"internal/session/home/control_unix.go: listenControl": {1, "a dial to the service's own control " +
		"socket, to tell a stale socket from a live service"},
	"internal/session/home/control_unix.go: dialControl": {1, "the CLI's dial to the service's own control socket"},
	// Not gateway clients: sign-in and CLI paths in packages the local
	// service imports. Each is built for its own reason.
	"internal/modelauth/login.go: Login": {1, "the administrator's ChatGPT sign-in (cmd/chatgpt-login, " +
		"sproozi init --chatgpt), run by the user, not the gateway"},
	"internal/modelauth/login.go: CheckModel": {1, "the administrator sign-in helper's model check " +
		"(cmd/chatgpt-login), run by the user, not the gateway"},
	"internal/session/profile/client.go: Connect": {3, "the CLI's remote executor client: a transport over " +
		"a Kubernetes port-forward dial, which must connect only through that dial"},
	"internal/session/remote/tunnel.go: portForwarder": {2, "the CLI's port-forward to a remote executor, " +
		"from the user's kubeconfig"},
	"internal/session/remote/discover.go: openCluster": {1, "the CLI's discovery of remote executors, " +
		"from the user's kubeconfig"},
	// Test support.
	"internal/gateway/routetest/routetest.go: Client": {1, "test support imported only by tests; its " +
		"client answers every request in process and never dials"},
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
	"net":               {"Dial", "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix"},
	"crypto/tls":        {"Dial", "DialWithDialer"},
	"net/http/httputil": {"NewSingleHostReverseProxy"},
	clientGoREST:        {"HTTPClientFor", "RESTClientFor", "UnversionedRESTClientFor", "TransportFor"},
	clientGoSPDY:        {"RoundTripperFor"},
	controllerClient:    {constructorNew, "NewWithWatch"},
	controllerCache:     {constructorNew},
	controllerRoot:      {"NewManager"},
	controllerMgr:       {constructorNew},
}

// clientsetBuilder reports whether name in a client-go package builds a
// clientset: kubernetes.NewForConfig and every typed client's.
func clientsetBuilder(importPath, name string) bool {
	return strings.HasPrefix(importPath, "k8s.io/client-go/") && strings.HasPrefix(name, "NewForConfig")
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

// findOutgoing reports where f builds an outgoing client, transport or
// connection: a composite literal or new() of a builtTypes type, a use of a
// usedNames name, or a client-go clientset builder.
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
	for _, decl := range f.Decls {
		scope := scopeOf(decl)
		ast.Inspect(decl, func(n ast.Node) bool {
			form := ""
			switch x := n.(type) {
			case *ast.CompositeLit:
				if t := built(x.Type); t != "" {
					form = t + " literal"
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && id.Obj == nil && len(x.Args) == 1 {
					if t := built(x.Args[0]); t != "" {
						form = "new(" + t + ")"
					}
				}
			case *ast.SelectorExpr:
				if p, name, ok := qualified(x); ok && (slices.Contains(usedNames[p], name) || clientsetBuilder(p, name)) {
					form = p + "." + name
				}
			}
			if form != "" {
				sites = append(sites, outgoingSite{scope: scope, line: fset.Position(n.Pos()).Line, form: form})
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

// TestOutgoingClientsAreBuiltOnlyHere fails when gateway code builds an
// outgoing HTTP client, transport or connection anywhere but this package,
// outside outgoingSites. It scans the non-test files of every package the
// gateways (cmd/gateway, internal/session/home) import from this module,
// for every platform, and of every package under scannedTrees.
//
// The scan reads syntax, not types, so it does not see:
//   - a client built in another module and handed in, such as a library
//     that falls back to http.DefaultClient when given none;
//   - a client copied by value (c := *client) or a transport cloned from
//     one this package built, then changed;
//   - a type alias or a named type of http.Transport or http.Client, a dot
//     import, or an element of a slice or map literal whose type is elided;
//   - an unaliased import whose package name differs from its path's last
//     element (other than a ".vN" suffix or hyphens);
//   - a connection made through reflection, cgo or another process.
func TestOutgoingClientsAreBuiltOnlyHere(t *testing.T) {
	fset := token.NewFileSet()
	packages := scannedPackages(t, fset)
	for _, dir := range neverImported {
		if _, imported := packages[dir]; imported {
			t.Errorf("the gateways import %s, the sandbox side, which must stay out of their closure", dir)
		}
	}
	counts := map[string]int{}
	for _, dir := range slices.Sorted(maps.Keys(packages)) {
		files := packages[dir]
		for _, file := range slices.Sorted(maps.Keys(files)) {
			for _, s := range findOutgoing(fset, files[file]) {
				key := file + ": " + s.scope
				if _, listed := outgoingSites[key]; !listed {
					t.Errorf("%s:%d builds %s outside internal/gateway/upstream; build it with upstream.NewTransport, "+
						"upstream.NewClient or upstream.NewKubernetesClient, or list its scope in outgoingSites "+
						"with the reason it must stay", file, s.line, s.form)
				}
				counts[key]++
			}
		}
	}
	for key, want := range outgoingSites {
		if got := counts[key]; got != want.count {
			t.Errorf("%s holds %d outgoing forms; outgoingSites lists %d", key, got, want.count)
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
func f(c any) { authentication.NewForConfig(c) }`, []string{"k8s.io/client-go/kubernetes.NewForConfig"}},
		{"controller-runtime client", `import "sigs.k8s.io/controller-runtime/pkg/client"
func f(c any) { client.New(c, client.Options{}) }`, []string{"sigs.k8s.io/controller-runtime/pkg/client.New"}},
		{"raw tls dial", `import "crypto/tls"
func f() { tls.Dial("tcp", "example.com:443", nil) }`, []string{"crypto/tls.Dial"}},
		{"dialer literal", `import "net"
var d = &net.Dialer{}`, []string{"net.Dialer literal"}},
		{"reverse proxy", `import "net/http/httputil"
var p = &httputil.ReverseProxy{}`, []string{"net/http/httputil.ReverseProxy literal"}},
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
