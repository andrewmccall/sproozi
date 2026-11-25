package upstream

import (
	"fmt"
	"net/http"
	"net/url"
	"os"

	"golang.org/x/net/http/httpproxy"
)

// The proxy variables, in both spellings. Go reads the upper-case one and
// falls back to the lower-case one when it is empty.
const (
	HTTPSProxyEnv   = "HTTPS_PROXY"
	httpsProxyLower = "https_proxy"
	HTTPProxyEnv    = "HTTP_PROXY"
	httpProxyLower  = "http_proxy"
	NoProxyEnv      = "NO_PROXY"
	noProxyLower    = "no_proxy"
	// requestMethodEnv set means the process runs as a CGI program, where
	// Go ignores HTTP_PROXY, which a request could set.
	requestMethodEnv = "REQUEST_METHOD"
)

// Environment is the upper-case names the gateways' references document.
var Environment = []string{HTTPSProxyEnv, HTTPProxyEnv, NoProxyEnv}

// proxySetting is one proxy variable as the environment sets it: the name
// that supplied the value, upper or lower case, and the value.
type proxySetting struct {
	name, value string
}

// lookup returns the upper-case variable when it is non-empty, else the
// lower-case one, as Go's own proxy function does.
func lookup(upper, lower string) proxySetting {
	if v := os.Getenv(upper); v != "" {
		return proxySetting{upper, v}
	}
	return proxySetting{lower, os.Getenv(lower)}
}

// environment is the proxy configuration the process environment gives,
// read now, with the names that supplied each value.
type environment struct {
	https, http, noProxy proxySetting
	cgi                  bool
}

func readEnvironment() environment {
	return environment{
		https:   lookup(HTTPSProxyEnv, httpsProxyLower),
		http:    lookup(HTTPProxyEnv, httpProxyLower),
		noProxy: lookup(NoProxyEnv, noProxyLower),
		cgi:     os.Getenv(requestMethodEnv) != "",
	}
}

// proxyFunc is Go's proxy rule for e: golang.org/x/net/http/httpproxy, the
// code net/http vendors for http.ProxyFromEnvironment, with the values read
// when it is built rather than once per process.
func (e environment) proxyFunc() func(*http.Request) (*url.URL, error) {
	config := httpproxy.Config{HTTPSProxy: e.https.value, HTTPProxy: e.http.value, NoProxy: e.noProxy.value,
		CGI: e.cgi}
	choose := config.ProxyFunc()
	return func(r *http.Request) (*url.URL, error) { return choose(r.URL) }
}

// CheckAPIHost refuses a Kubernetes API host that the environment would
// send through a proxy. The Kubernetes gateway authenticates every sandbox
// and keeps its budget ledger through that API, so it does not leave that
// to a proxy by accident; the error names the variable and the host to add
// to NO_PROXY. It never repeats a proxy URL, which can hold a password.
func CheckAPIHost(host string) error {
	u, err := url.Parse(host)
	if err != nil || u.Host == "" {
		return fmt.Errorf("the Kubernetes API host %q is not a URL", host)
	}
	e := readEnvironment()
	proxy, err := e.proxyFunc()(&http.Request{URL: u})
	if err != nil {
		return fmt.Errorf("the proxy for the Kubernetes API at %s cannot be chosen: %w", host, err)
	}
	if proxy == nil {
		return nil
	}
	variable := e.https.name
	if u.Scheme == "http" {
		variable = e.http.name
	}
	return fmt.Errorf("%s is set and %s does not exclude the Kubernetes API at %s: add %s, or the cluster's "+
		"service address range, to %s", variable, NoProxyEnv, host, u.Hostname(), NoProxyEnv)
}
