package main

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	mcpgateway "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	proxyTestUser     = "gateway-proxy-user"
	proxyTestPassword = "gateway-proxy-s3cret"
	// proxiedTarget is what every client asks for. The httptest certificate
	// covers example.com, and the proxy connects, so it is never resolved.
	proxiedTarget = "https://example.com/"
)

// TestEveryOutgoingClientUsesTheProxy builds each of the gateway's outgoing
// clients as main does, with HTTPS_PROXY naming a local CONNECT proxy that
// tunnels every request to a fixture origin, and sends one request. The proxy
// must see a CONNECT for example.com:443 carrying Basic credentials. A client
// with the system's roots then fails to verify the fixture, which proves the
// tunnel reached it and TLS stayed the client's own; a client whose roots
// trust the fixture is served. The proxy rule is read when a client is built,
// not once per process, so t.Setenv applies without a child process.
func TestEveryOutgoingClientUsesTheProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"kind":"Status"}`)
	}))
	defer origin.Close()
	proxy := upstreamtest.NewConnectProxy(t, origin.Listener.Addr().String())
	clearProxyVariables(t)
	t.Setenv(upstream.HTTPSProxyEnv, proxy.ProxyURL(proxyTestUser, proxyTestPassword))
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	fixtureAPI := &rest.Config{Host: "https://example.com", BearerToken: "token",
		TLSClientConfig: rest.TLSClientConfig{CAData: ca}}
	kube, _, err := newKubernetesUpstreamClient(fixtureAPI)
	if err != nil {
		t.Fatal(err)
	}
	controlPlane, err := upstream.NewControlPlaneClient(fixtureAPI)
	if err != nil {
		t.Fatal(err)
	}
	mcp := mcpgateway.NewHandler(mcpgateway.HandlerConfig{})
	for _, tc := range []struct {
		name   string
		send   func(*http.Request) (*http.Response, error)
		served bool
	}{
		{"K1-model", newModelClient().Do, false},
		{"K2-upstream", newUpstreamClient(upstream.CallTimeout).Do, false},
		{"K3-key-check", newUpstreamClient(time.Minute).Do, false},
		{"K4-refresh", modelauth.NewRefreshClient().Do, false},
		{"K5-mcp", upstreamtest.RoundTripperField(t, mcp, "transport").RoundTrip, false},
		{"K6-kubernetes", kube.Do, true},
		{"K7-K9-control-plane", controlPlane.Do, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(proxy.Connects())
			req, _ := http.NewRequest(http.MethodGet, proxiedTarget, nil)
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

// The gateway does not start on a proxy value it cannot honour exactly, and
// otherwise logs the proxies by scheme, host and port only.
func TestGatewayStartsOnlyWithAProxyItCanHonour(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"no proxy", "", "no proxy (HTTPS_PROXY and HTTP_PROXY are unset)"},
		{"a proxy with credentials", "http://" + proxyTestUser + ":" + proxyTestPassword + "@proxy.example:3128",
			"HTTPS_PROXY http://proxy.example:3128, HTTP_PROXY unset, NO_PROXY unset"},
		{"a value Go would ignore", "http://proxy.example:3128/%zz", "HTTPS_PROXY is not a URL Go can use as a proxy"},
		{"SOCKS", "socks5h://proxy.example:1080", `HTTPS_PROXY names a "socks5h" proxy`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validGatewayEnvironment(t)
			clearProxyVariables(t)
			t.Setenv(upstream.HTTPSProxyEnv, tc.value)
			cfg, err := loadStartupConfig()
			got := ""
			if err != nil {
				got = err.Error()
			} else {
				got = cfg.proxy
			}
			if !strings.Contains(got, tc.want) || strings.Contains(got, proxyTestPassword) {
				t.Fatalf("start-up = %q, want %q and no password", got, tc.want)
			}
		})
	}
}
