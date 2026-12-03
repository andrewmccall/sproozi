package localsetup

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// sproozi init's provider check takes the gateway's path: through the proxy
// the environment names, verifying the provider against its own roots, and
// refusing a proxy value the gateway would refuse.
func TestProviderCheckUsesTheGatewaysProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-check" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer origin.Close()
	proxy := upstreamtest.NewConnectProxy(t, origin.Listener.Addr().String())
	dir := testutil.PrivateDir(t)
	key, ca := filepath.Join(dir, "key"), filepath.Join(dir, "ca.pem")
	if err := testutil.WriteFile(key, []byte("sk-check"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}),
		0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range upstream.ProxyVariables {
		t.Setenv(name, "")
	}
	t.Setenv(upstream.HTTPSProxyEnv, proxy.URL)
	if err := CheckCredential(t.Context(), harness.NativeCodex, "https://example.com", ca, key); err != nil {
		t.Fatalf("the check through the proxy: %v", err)
	}
	if connects := proxy.Connects(); len(connects) != 1 || connects[0].Authority != "example.com:443" {
		t.Fatalf("the proxy saw %+v", connects)
	}
	t.Setenv(upstream.HTTPSProxyEnv, "socks5://proxy.example:1080")
	if err := CheckCredential(t.Context(), harness.NativeCodex, "https://example.com", ca, key); err == nil ||
		!strings.Contains(err.Error(), `HTTPS_PROXY names a "socks5" proxy`) {
		t.Fatalf("the check with a SOCKS proxy: %v", err)
	}
}

// sproozi doctor names the running service's outgoing proxy, and says when
// this command's environment would give a service started from it another
// proxy, or would stop it starting, without printing credentials.
func TestDoctorDescribesTheServiceProxy(t *testing.T) {
	const service = "HTTPS_PROXY http://proxy.example:3128, HTTP_PROXY unset, NO_PROXY unset"
	for _, tc := range []struct {
		name, own string
		wants     []string
	}{
		{"the same proxy", "http://user:pass@proxy.example:3128", []string{"the gateway's outgoing proxy: " + service}},
		{"another proxy here", "", []string{service, "a service started from this environment would use no proxy"}},
		{"a value here that stops a start", "socks5://user:pass@proxy.example:1080",
			[]string{service, "would not start", `HTTPS_PROXY names a "socks5" proxy`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range upstream.ProxyVariables {
				t.Setenv(name, "")
			}
			t.Setenv(upstream.HTTPSProxyEnv, tc.own)
			detail := proxyDetail(service)
			for _, want := range tc.wants {
				if !strings.Contains(detail, want) {
					t.Errorf("detail = %q, want %q", detail, want)
				}
			}
			if strings.Contains(detail, "pass") || strings.Contains(detail, "user") {
				t.Fatalf("detail repeats credentials: %q", detail)
			}
			if tc.name == "the same proxy" && strings.Contains(detail, "would") {
				t.Fatalf("detail warns about the same proxy: %q", detail)
			}
		})
	}
}
