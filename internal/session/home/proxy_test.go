package home

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpgateway "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	localProxyUser     = "local-proxy-user"
	localProxyPassword = "local-proxy-s3cret"
)

// setLocalProxy empties every proxy variable for this test, then sets env.
func setLocalProxy(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range upstream.ProxyVariables {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
}

// TestEveryLocalClientUsesTheProxy builds each of the local gateway's
// outgoing clients as the service does, with HTTPS_PROXY naming a local
// CONNECT proxy that tunnels to a fixture origin. The proxy must see a
// CONNECT for example.com:443 with Basic credentials from every client. The
// model client with gateway.providerCAFile set to the fixture's CA and the
// Kubernetes client with the fixture's CA are served through the tunnel,
// proving their own roots verify the origin inside it; a client with the
// system's roots fails to verify the fixture.
func TestEveryLocalClientUsesTheProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "fixture")
	}))
	defer origin.Close()
	proxy := upstreamtest.NewConnectProxy(t, origin.Listener.Addr().String())
	setLocalProxy(t, map[string]string{upstream.HTTPSProxyEnv: proxy.ProxyURL(localProxyUser, localProxyPassword)})
	dir := testutil.PrivateDir(t)
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := testutil.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ca := write("fixture-ca.pem", pem.EncodeToMemory(&pem.Block{Type: fixtureCertificatePEM, Bytes: origin.Certificate().Raw}))
	model, err := provider(GatewayConfig{ProviderURL: "https://example.com", ProviderTokenFile: write("key", []byte("key")),
		ProviderCAFile: ca}, harness.NativeCodex)
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	c.Gateway.GitHub = &GitHubConfig{AppID: 1, InstallationID: 2, PrivateKeyFile: write("github.pem",
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	c.Gateway.Kubernetes = &KubernetesConfig{UpstreamURL: "https://example.com", TokenFile: write("kube-token",
		[]byte("kube-token")), CAFile: ca}
	target := gatewaydocker.GatewayConfig{Certificates: map[string]tls.Certificate{}}
	if err := nativeServices(c, tls.Certificate{}, &target); err != nil {
		t.Fatal(err)
	}
	mcp := mcpgateway.NewHandler(mcpgateway.HandlerConfig{HTTPClient: target.MCPClient})
	for _, tc := range []struct {
		name   string
		send   func(*http.Request) (*http.Response, error)
		served bool
	}{
		{"H1-model-provider-ca", model.HTTPClient.Do, true},
		{"H2-github", target.GitHub.HTTPClient.Do, false},
		{"H3-kubernetes", target.Kubernetes.Client.Do, true},
		{"H4-refresh", modelauth.NewRefreshClient().Do, false},
		{"H5-mcp", upstreamtest.RoundTripperField(t, mcp, "transport").RoundTrip, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(proxy.Connects())
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
			response, err := tc.send(req)
			if response != nil {
				_ = response.Body.Close()
			}
			connects := proxy.Connects()[before:]
			if len(connects) != 1 || connects[0].Authority != "example.com:443" ||
				!strings.HasPrefix(connects[0].Authorization, "Basic ") {
				t.Fatalf("the proxy saw %+v, want one CONNECT example.com:443 with Basic credentials", connects)
			}
			if tc.served != (err == nil && response.StatusCode == http.StatusOK) {
				t.Fatalf("served = %v, want %v (err %v)", err == nil, tc.served, err)
			}
			if !tc.served && !strings.Contains(err.Error(), "certificate") {
				t.Fatalf("a client with the system's roots: %v, want a certificate failure", err)
			}
		})
	}
}

// The loopback provider fixture approvedProviderURL allows stays direct and
// plain HTTP whatever HTTP_PROXY says: Go never proxies a loopback address.
func TestTheLoopbackProviderFixtureIsNeverProxied(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer origin.Close()
	proxy := upstreamtest.NewConnectProxy(t, "127.0.0.1:1")
	setLocalProxy(t, map[string]string{upstream.HTTPProxyEnv: proxy.URL, upstream.HTTPSProxyEnv: proxy.URL})
	// Claude Code signs in itself, so no key file is needed.
	model, err := provider(GatewayConfig{ProviderURL: origin.URL}, harness.NativeClaude)
	if err != nil {
		t.Fatal(err)
	}
	response, err := model.HTTPClient.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if string(body) != "direct" || len(proxy.Connects())+len(proxy.Plain()) != 0 {
		t.Fatalf("the loopback fixture answered %q; the proxy saw %v %v", body, proxy.Connects(), proxy.Plain())
	}
}

// A sandbox's proxy variables point at its gateway and live only in the
// container's environment; the gateway's own variables come from this
// process. Neither reaches the other: a sandbox environment built while this
// process names another proxy still names only the gateway, and the
// gateway's description of its proxy never shows the sandbox's.
func TestSandboxAndGatewayProxyVariablesStaySeparate(t *testing.T) {
	setLocalProxy(t, map[string]string{upstream.HTTPSProxyEnv: "http://corporate.example:3128",
		upstream.NoProxyEnv: "internal.example"})
	gateway, _ := url.Parse("https://192.168.65.254:18443")
	gateway.User = url.UserPassword("sproozi", "sandbox-token")
	env := sandboxProxyEnvironment(gateway)
	for _, want := range []string{"NO_PROXY=", "no_proxy=", "HTTP_PROXY=" + gateway.String(),
		"HTTPS_PROXY=" + gateway.String(), "http_proxy=" + gateway.String(), "https_proxy=" + gateway.String()} {
		if !slices.Contains(env, want) {
			t.Errorf("the sandbox environment %v lacks %q", env, want)
		}
	}
	for _, kv := range env {
		if strings.Contains(kv, "corporate.example") || strings.Contains(kv, "internal.example") {
			t.Fatalf("the gateway's own proxy reached the sandbox: %q", kv)
		}
	}
	description, err := upstream.Check()
	if err != nil || description != "HTTPS_PROXY http://corporate.example:3128, HTTP_PROXY unset, NO_PROXY internal.example" ||
		strings.Contains(description, "sandbox-token") || strings.Contains(description, "192.168.65.254") {
		t.Fatalf("the gateway's proxy = %q, %v", description, err)
	}
}

// The service does not start on a proxy value it cannot honour exactly.
func TestServiceRefusesAProxyItCannotHonour(t *testing.T) {
	setLocalProxy(t, map[string]string{upstream.HTTPSProxyEnv: "socks5://" + localProxyUser + ":" +
		localProxyPassword + "@proxy.example:1080"})
	_, err := Open(Config{}, nil)
	if err == nil || !strings.Contains(err.Error(), `HTTPS_PROXY names a "socks5" proxy`) ||
		strings.Contains(err.Error(), localProxyPassword) {
		t.Fatalf("Open = %v, want a refusal naming HTTPS_PROXY without its value", err)
	}
}
