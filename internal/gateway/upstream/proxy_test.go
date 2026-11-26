package upstream_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/pki"
	"golang.org/x/net/http/httpproxy"
)

func TestMain(m *testing.M) {
	upstreamtest.ClearProxyEnvironment()
	os.Exit(m.Run())
}

const (
	proxyUser     = "proxy-user"
	proxyPassword = "proxy-s3cret"
	// target is the name every request asks for. The httptest certificate
	// covers it, and the proxy, not the client, connects, so it is never
	// resolved or contacted.
	target = "https://example.com/"
	// lowerHTTPSProxy is HTTPS_PROXY's lower-case spelling.
	lowerHTTPSProxy = "https_proxy"
)

// setProxy empties every proxy variable for this test, then sets env.
func setProxy(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range upstream.ProxyVariables {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
}

// fixture is a TLS origin answering "fixture", and a pool that trusts it.
func fixture(t *testing.T) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "fixture")
	}))
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return server, roots
}

func get(client *http.Client, url string) (string, error) {
	response, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

// A transport built while HTTPS_PROXY is set tunnels through it, sends the
// proxy's user information as Basic Proxy-Authorization on the CONNECT, and
// still verifies the origin against its own roots inside the tunnel.
func TestTransportTunnelsThroughTheProxyAndVerifiesTheOrigin(t *testing.T) {
	origin, roots := fixture(t)
	proxy := upstreamtest.NewConnectProxy(t, origin.Listener.Addr().String())
	setProxy(t, map[string]string{upstream.HTTPSProxyEnv: proxy.ProxyURL(proxyUser, proxyPassword)})
	client := upstream.NewClient(upstream.NewTransport(upstream.TransportOptions{
		TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}), upstream.ClientOptions{Timeout: 10 * time.Second})
	if body, err := get(client, target); err != nil || body != "fixture" {
		t.Fatalf("through the proxy: %q, %v", body, err)
	}
	connects := proxy.Connects()
	if len(connects) != 1 || connects[0].Authority != "example.com:443" ||
		!strings.HasPrefix(connects[0].Authorization, "Basic ") {
		t.Fatalf("the proxy saw %+v, want one CONNECT example.com:443 with Basic credentials", connects)
	}
	system := upstream.NewClient(upstream.NewTransport(upstream.TransportOptions{}), upstream.ClientOptions{})
	_, err := get(system, target)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an origin the client's roots do not trust was accepted through the proxy: %v", err)
	}
	if strings.Contains(err.Error(), proxyPassword) || strings.Contains(err.Error(), proxyUser) {
		t.Fatalf("the error repeats the proxy's user information: %v", err)
	}
}

// A plain http:// request the variables would send through a proxy fails,
// and the proxy receives nothing.
func TestPlainHTTPNeverGoesThroughAProxy(t *testing.T) {
	proxy := upstreamtest.NewConnectProxy(t, "127.0.0.1:1")
	setProxy(t, map[string]string{upstream.HTTPProxyEnv: proxy.ProxyURL(proxyUser, proxyPassword)})
	client := upstream.NewClient(upstream.NewTransport(upstream.TransportOptions{}), upstream.ClientOptions{})
	_, err := get(client, "http://example.com/")
	if !errors.Is(err, upstream.ErrPlainHTTPThroughProxy) {
		t.Fatalf("a plain http request through a proxy: %v", err)
	}
	if len(proxy.Connects())+len(proxy.Plain()) != 0 {
		t.Fatalf("the proxy received %v %v", proxy.Connects(), proxy.Plain())
	}
}

// proxyChoice is what a transport built with env chooses for url: "" for
// direct, the proxy's URL, or "error".
func proxyChoice(t *testing.T, env map[string]string, url string) string {
	t.Helper()
	setProxy(t, env)
	transport := upstream.NewTransport(upstream.TransportOptions{})
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := transport.Proxy(req)
	switch {
	case err != nil:
		return "error"
	case u == nil:
		return ""
	}
	return u.String()
}

// The rule is Go's: upper case wins, loopback and localhost are never
// proxied, NO_PROXY takes names, suffixes, addresses and CIDR ranges. The
// rule is read when a transport is built, so these t.Setenv calls apply
// without a child process.
func TestProxyRuleFollowsGo(t *testing.T) {
	const upper, lower = "http://upper.example:3128", "http://lower.example:3128"
	for _, tc := range []struct {
		name string
		env  map[string]string
		url  string
		want string
	}{
		{"nothing set", nil, target, ""},
		{"upper case", map[string]string{upstream.HTTPSProxyEnv: upper}, target, upper},
		{"lower case when upper is empty", map[string]string{lowerHTTPSProxy: lower}, target, lower},
		{"upper case wins", map[string]string{upstream.HTTPSProxyEnv: upper, lowerHTTPSProxy: lower}, target, upper},
		{"NO_PROXY names the host", map[string]string{upstream.HTTPSProxyEnv: upper, upstream.NoProxyEnv: "example.com"},
			target, ""},
		{"NO_PROXY suffix", map[string]string{upstream.HTTPSProxyEnv: upper, upstream.NoProxyEnv: ".svc"},
			"https://mcp.tools.svc/mcp", ""},
		{"NO_PROXY CIDR", map[string]string{upstream.HTTPSProxyEnv: upper, upstream.NoProxyEnv: "10.96.0.0/12"},
			"https://10.96.0.1/api", ""},
		{"lower-case no_proxy", map[string]string{upstream.HTTPSProxyEnv: upper, "no_proxy": "example.com"}, target, ""},
		{"an address outside NO_PROXY", map[string]string{upstream.HTTPSProxyEnv: upper,
			upstream.NoProxyEnv: "10.96.0.0/12"}, "https://192.0.2.1/", upper},
		{"loopback never", map[string]string{upstream.HTTPSProxyEnv: upper}, "https://127.0.0.1:8443/", ""},
		{"localhost never", map[string]string{upstream.HTTPSProxyEnv: upper}, "https://localhost:8443/", ""},
		{"HTTP_PROXY does not carry https", map[string]string{upstream.HTTPProxyEnv: upper}, target, ""},
		{"plain http through a proxy", map[string]string{upstream.HTTPProxyEnv: upper}, "http://example.com/", "error"},
		{"plain http to loopback", map[string]string{upstream.HTTPProxyEnv: upper}, "http://127.0.0.1:8080/", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyChoice(t, tc.env, tc.url); got != tc.want {
				t.Fatalf("proxy for %s = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

// Check refuses a value Go would ignore and a scheme other than http or
// https, names the variable but never the value, and describes the proxies
// by scheme, host and port only.
func TestCheckRefusesWhatGoWouldIgnoreAndNeverPrintsCredentials(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    string
		refused bool
	}{
		{"nothing set", nil, "no proxy (HTTPS_PROXY and HTTP_PROXY are unset)", false},
		{"https proxy with credentials", map[string]string{upstream.HTTPSProxyEnv: "http://" + proxyUser + ":" + proxyPassword +
			"@proxy.example:3128/path", upstream.NoProxyEnv: "10.96.0.0/12, .svc"},
			"HTTPS_PROXY http://proxy.example:3128, HTTP_PROXY unset, NO_PROXY 10.96.0.0/12,.svc", false},
		{"no scheme reads as http", map[string]string{lowerHTTPSProxy: "proxy.example:3128"},
			"https_proxy http://proxy.example:3128, HTTP_PROXY unset, NO_PROXY unset", false},
		{"https proxy without a port", map[string]string{upstream.HTTPProxyEnv: "https://proxy.example"},
			"HTTPS_PROXY unset, HTTP_PROXY https://proxy.example:443, NO_PROXY unset", false},
		{"a value Go would drop", map[string]string{upstream.HTTPSProxyEnv: "http://" + proxyUser + ":" + proxyPassword +
			"@proxy.example:3128/%zz"}, "HTTPS_PROXY is not a URL Go can use as a proxy", true},
		{"SOCKS", map[string]string{upstream.HTTPSProxyEnv: "socks5://proxy.example:1080"},
			`HTTPS_PROXY names a "socks5" proxy; only http and https proxies are supported`, true},
		{"another scheme", map[string]string{upstream.HTTPProxyEnv: "ftp://proxy.example"},
			`HTTP_PROXY names a "ftp" proxy`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setProxy(t, tc.env)
			description, err := upstream.Check()
			got := description
			if err != nil {
				got = err.Error()
			}
			if (err != nil) != tc.refused || !strings.Contains(got, tc.want) {
				t.Fatalf("Check = %q, %v; want %q (refused %t)", description, err, tc.want, tc.refused)
			}
			if strings.Contains(got, proxyPassword) || strings.Contains(got, proxyUser) {
				t.Fatalf("Check repeats the proxy's user information: %q", got)
			}
		})
	}
}

// An https:// proxy's certificate is verified with the client's own TLS
// settings. A client with a private pool reaches its origin through it only
// when that pool also trusts the proxy; otherwise it fails closed before
// the CONNECT, as a client with the system's roots does against a proxy
// whose CA is private.
func TestHTTPSProxyIsVerifiedWithTheClientsOwnRoots(t *testing.T) {
	origin, originRoots := fixture(t)
	ca, err := pki.NewCA("proxy test", time.Now(), 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(ca, pki.Names{IPs: []string{"127.0.0.1"}}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(leaf.Certificate, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	proxy := upstreamtest.NewTLSConnectProxy(t, origin.Listener.Addr().String(), certificate)
	setProxy(t, map[string]string{upstream.HTTPSProxyEnv: proxy.ProxyURL(proxyUser, proxyPassword)})
	both := originRoots.Clone()
	if !both.AppendCertsFromPEM(ca.Certificate) {
		t.Fatal("no proxy CA")
	}
	for _, tc := range []struct {
		name   string
		roots  *x509.CertPool
		served bool
	}{
		{"a private pool without the proxy's CA", originRoots, false},
		{"the system's roots", nil, false},
		{"a private pool with the proxy's CA", both, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(proxy.Connects())
			client := upstream.NewClient(upstream.NewTransport(upstream.TransportOptions{
				TLS: &tls.Config{RootCAs: tc.roots, MinVersion: tls.VersionTLS12}}), upstream.ClientOptions{Timeout: 10 * time.Second})
			body, err := get(client, target)
			if tc.served != (err == nil && body == "fixture") {
				t.Fatalf("through an https proxy: %q, %v", body, err)
			}
			if !tc.served {
				if !strings.Contains(err.Error(), "certificate") || len(proxy.Connects()) != before {
					t.Fatalf("an untrusted https proxy: %v, CONNECTs %d", err, len(proxy.Connects())-before)
				}
				if strings.Contains(err.Error(), proxyPassword) {
					t.Fatalf("the error repeats the proxy's password: %v", err)
				}
			}
		})
	}
}

// Check refuses every value Go would not use as written, including one Go
// reads again with "http://" in front and so takes for a proxy whose host
// is "http:". It accepts the values Go reads as the proxy they describe,
// and for each the description names the scheme, host and port of the proxy
// golang.org/x/net/http/httpproxy would use.
func TestCheckRefusesEveryValueGoCannotUse(t *testing.T) {
	const (
		dropped = "Go would ignore it and connect directly"
		misread = "Go would not use it as written"
	)
	for _, tc := range []struct {
		value string
		// refused is "" for an accepted value, else text the refusal holds.
		refused string
	}{
		{"http://h:3128", ""},
		{"https://h:3128", ""},
		{"h:3128", ""},
		{"http://u:p%23ss@h:1", ""},
		{"http://[::1]:3128", ""},
		{"http://h:3128/", ""},
		{"http://u:p#ss@h.example:1", misread},
		{"http://u:p/ss@h.example:1", misread},
		{"http://u:p?ss@h.example:1", misread},
		{"http://u:p ss@h.example:1", misread},
		{"http://", misread},
		{"https://", misread},
		{"http://p.example:badport", misread},
		{"/foo", misread},
		{"http:p.example", misread},
		{"socks5://h:1080", "only http and https proxies are supported"},
		{"ftp://h", "only http and https proxies are supported"},
		{"http://h:1/%zz", dropped},
		{" http://h:3128", dropped},
	} {
		t.Run(tc.value, func(t *testing.T) {
			setProxy(t, map[string]string{upstream.HTTPSProxyEnv: tc.value})
			description, err := upstream.Check()
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("Check = %q, %v; want a refusal holding %q", description, err, tc.refused)
				}
				if strings.Contains(err.Error(), "ss@") || strings.Contains(err.Error(), "h.example") {
					t.Fatalf("the refusal repeats the value: %v", err)
				}
				if tc.refused == misread && !strings.Contains(err.Error(), "percent-encoded") {
					t.Fatalf("the refusal does not say to percent-encode: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check refused %q: %v", tc.value, err)
			}
			goes, err := (&httpproxy.Config{HTTPSProxy: tc.value}).ProxyFunc()(&neturl.URL{Scheme: "https", Host: "proxied.example"})
			if err != nil || goes == nil {
				t.Fatalf("Go would not use %q: %v, %v", tc.value, goes, err)
			}
			port := goes.Port()
			if port == "" {
				port = map[string]string{"http": "80", "https": "443"}[goes.Scheme]
			}
			want := "HTTPS_PROXY " + goes.Scheme + "://" + net.JoinHostPort(goes.Hostname(), port)
			if !strings.HasPrefix(description, want+",") {
				t.Fatalf("Check describes %q as %q; Go would use %s", tc.value, description, want)
			}
		})
	}
}
