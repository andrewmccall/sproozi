package upstream

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// clearProxyEnvironment empties every variable Go's proxy rule reads, for
// this test only.
func clearProxyEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{HTTPSProxyEnv, httpsProxyLower, HTTPProxyEnv, httpProxyLower, NoProxyEnv,
		noProxyLower, requestMethodEnv} {
		t.Setenv(name, "")
	}
}

// innermost unwraps client-go's round-trippers to its *http.Transport.
func innermost(t *testing.T, c *http.Client) *http.Transport {
	t.Helper()
	rt := c.Transport
	for {
		w, ok := rt.(interface{ WrappedRoundTripper() http.RoundTripper })
		if !ok {
			break
		}
		rt = w.WrappedRoundTripper()
	}
	transport, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("innermost round-tripper is %T", rt)
	}
	return transport
}

func proxyFor(t *testing.T, transport *http.Transport, target string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := transport.Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	if u == nil {
		return ""
	}
	return u.String()
}

func typeName(v any) string { return fmt.Sprintf("%T", v) }

const (
	testAPIHost = "https://10.96.0.1:443"
	testProxy   = "http://proxy.example:3128"
)

// The shared control-plane client uses the proxy variables by Go's rule,
// read when it is built, has no whole-call timeout whatever the config
// says, and names itself with client-go's user agent.
func TestControlPlaneClientUsesTheEnvironmentProxy(t *testing.T) {
	clearProxyEnvironment(t)
	t.Setenv(HTTPSProxyEnv, testProxy)
	t.Setenv(NoProxyEnv, "10.96.0.0/12,.svc")
	client, err := NewControlPlaneClient(&rest.Config{Host: testAPIHost, BearerToken: "token",
		Timeout: 5 * time.Second, TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	if err != nil {
		t.Fatal(err)
	}
	if client.Timeout != 0 {
		t.Fatalf("the shared client's timeout is %v; it would cut the cache's watches", client.Timeout)
	}
	transport := innermost(t, client)
	if got := proxyFor(t, transport, "https://example.com/"); got != testProxy {
		t.Fatalf("proxy for an outside host = %q", got)
	}
	for _, excluded := range []string{testAPIHost + "/api", "https://kubernetes.default.svc/api"} {
		if got := proxyFor(t, transport, excluded); got != "" {
			t.Fatalf("proxy for %s = %q; NO_PROXY excludes it", excluded, got)
		}
	}
	wrapped := false
	for rt := client.Transport; rt != nil; {
		if strings.Contains(strings.ToLower(typeName(rt)), "useragent") {
			wrapped = true
		}
		w, ok := rt.(interface{ WrappedRoundTripper() http.RoundTripper })
		if !ok {
			break
		}
		rt = w.WrappedRoundTripper()
	}
	if !wrapped {
		t.Fatal("the shared client sets no user agent")
	}
}

// The Kubernetes gateway refuses an API host the proxy variables would
// send through a proxy, naming the variable and the host to add.
func TestCheckAPIHostRefusesAProxiedAPIServer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		wants []string
	}{
		{"no proxy", nil, nil},
		{"proxy without NO_PROXY", map[string]string{HTTPSProxyEnv: "http://user:secret@proxy.example:3128"},
			[]string{"HTTPS_PROXY is set and NO_PROXY does not exclude the Kubernetes API at " + testAPIHost,
				"add 10.96.0.1"}},
		{"lower-case proxy", map[string]string{httpsProxyLower: testProxy},
			[]string{"https_proxy is set"}},
		{"NO_PROXY names the address", map[string]string{HTTPSProxyEnv: testProxy,
			NoProxyEnv: "10.96.0.1"}, nil},
		{"no_proxy covers the range", map[string]string{HTTPSProxyEnv: testProxy,
			noProxyLower: "10.96.0.0/12"}, nil},
		{"only HTTP_PROXY", map[string]string{HTTPProxyEnv: testProxy}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProxyEnvironment(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			err := CheckAPIHost(testAPIHost)
			if len(tc.wants) == 0 {
				if err != nil {
					t.Fatalf("CheckAPIHost = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckAPIHost accepted a proxied API host")
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("CheckAPIHost = %q, want it to contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user") {
				t.Fatalf("the refusal repeats the proxy's user information: %v", err)
			}
		})
	}
}
