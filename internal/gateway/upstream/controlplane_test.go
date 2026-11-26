package upstream

import (
	"fmt"
	"net/http"
	"net/url"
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
	testAPIHost    = "https://10.96.0.1:443"
	testProxy      = "http://proxy.example:3128"
	schemelessHost = "api.example:6443"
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
			err := CheckAPIHost(&rest.Config{Host: testAPIHost})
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

// A host without a scheme is read as client-go reads it: https when the
// config has a CA, a client certificate or Insecure, else http. With no
// proxy set it never stops the gateway, whatever the host looks like.
func TestCheckAPIHostReadsAHostAsClientGoDoes(t *testing.T) {
	withCA := rest.TLSClientConfig{CAData: []byte("ca")}
	for _, tc := range []struct {
		name    string
		config  rest.Config
		env     map[string]string
		wantErr string
	}{
		{"scheme-less host, no proxy", rest.Config{Host: schemelessHost}, nil, ""},
		{"localhost, no proxy", rest.Config{Host: "localhost:6443"}, nil, ""},
		{"a value that is no URL, no proxy", rest.Config{Host: "%zz"}, nil, ""},
		{"scheme-less with a CA is https", rest.Config{Host: schemelessHost, TLSClientConfig: withCA},
			map[string]string{HTTPSProxyEnv: testProxy}, "HTTPS_PROXY is set"},
		{"scheme-less without TLS settings is http", rest.Config{Host: schemelessHost},
			map[string]string{HTTPSProxyEnv: testProxy}, ""},
		{"scheme-less without TLS settings, HTTP_PROXY", rest.Config{Host: schemelessHost},
			map[string]string{HTTPProxyEnv: testProxy}, "HTTP_PROXY is set"},
		{"scheme-less, excluded", rest.Config{Host: schemelessHost, TLSClientConfig: withCA},
			map[string]string{HTTPSProxyEnv: testProxy, NoProxyEnv: "api.example"}, ""},
		{"a host with a path client-go refuses", rest.Config{Host: "api.example:6443/x"},
			map[string]string{HTTPSProxyEnv: testProxy}, "is not a URL"},
		{"a kubeconfig proxy is the administrator's choice",
			rest.Config{Host: testAPIHost, Proxy: func(*http.Request) (*url.URL, error) { return nil, nil }},
			map[string]string{HTTPSProxyEnv: testProxy}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProxyEnvironment(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			err := CheckAPIHost(&tc.config)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("CheckAPIHost = %v, want nil", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("CheckAPIHost = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A Proxy the rest config already sets, as a kubeconfig's proxy-url does, is
// the explicit and more specific choice and is kept; a config without one
// gets the environment rule. Both clients that reach the Kubernetes API
// follow this.
func TestKubernetesClientsKeepAConfigProxy(t *testing.T) {
	clearProxyEnvironment(t)
	t.Setenv(HTTPSProxyEnv, testProxy)
	const explicit = "http://kubeconfig-proxy.example:8080"
	explicitURL, err := url.Parse(explicit)
	if err != nil {
		t.Fatal(err)
	}
	base := rest.Config{Host: testAPIHost, BearerToken: "token", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	for name, build := range map[string]func(*rest.Config) (*http.Client, error){
		"control plane": NewControlPlaneClient,
		"kubernetes": func(c *rest.Config) (*http.Client, error) {
			return NewKubernetesClient(c, ClientOptions{Timeout: time.Second})
		},
	} {
		t.Run(name, func(t *testing.T) {
			set := base
			set.Proxy = func(*http.Request) (*url.URL, error) { return explicitURL, nil }
			client, err := build(&set)
			if err != nil {
				t.Fatal(err)
			}
			if got := proxyFor(t, innermost(t, client), "https://example.com/"); got != explicit {
				t.Fatalf("proxy with a config proxy = %q, want %q", got, explicit)
			}
			unset := base
			client, err = build(&unset)
			if err != nil {
				t.Fatal(err)
			}
			if got := proxyFor(t, innermost(t, client), "https://example.com/"); got != testProxy {
				t.Fatalf("proxy without a config proxy = %q, want the environment's %q", got, testProxy)
			}
		})
	}
}
