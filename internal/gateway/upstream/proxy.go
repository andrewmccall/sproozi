package upstream

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/net/http/httpproxy"
	"k8s.io/client-go/rest"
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
	// schemeHTTP is plain HTTP, which never goes through a proxy.
	schemeHTTP  = "http"
	schemeHTTPS = "https"
	// requestMethodEnv set means the process runs as a CGI program, where
	// Go ignores HTTP_PROXY, which a request could set.
	requestMethodEnv = "REQUEST_METHOD"
)

// Environment is the upper-case names the gateways' references document.
var Environment = []string{HTTPSProxyEnv, HTTPProxyEnv, NoProxyEnv}

// ProxyVariables are every variable the proxy rule reads, in both
// spellings, for tests that clear them.
var ProxyVariables = []string{HTTPSProxyEnv, httpsProxyLower, HTTPProxyEnv, httpProxyLower, NoProxyEnv,
	noProxyLower, requestMethodEnv}

// ErrPlainHTTPThroughProxy is the error a transport returns for a plain
// http:// request the proxy variables would send through a proxy. Go would
// write the whole request, credentials included, to the proxy in clear.
var ErrPlainHTTPThroughProxy = errors.New("upstream: a plain http request would go through a proxy; " +
	"only https requests may use one")

// proxySetting is one proxy variable as the environment sets it: the name
// that supplied the value, upper or lower case, and the value.
type proxySetting struct {
	name, value string
}

// lookup returns the upper-case variable when it is non-empty, else the
// lower-case one, as Go's own proxy rule does.
func lookup(upper, lower string) proxySetting {
	if v := os.Getenv(upper); v != "" {
		return proxySetting{upper, v}
	}
	if v := os.Getenv(lower); v != "" {
		return proxySetting{lower, v}
	}
	return proxySetting{name: upper}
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

// choose is Go's proxy rule for e: golang.org/x/net/http/httpproxy, the code
// net/http vendors for http.ProxyFromEnvironment, with the values read when
// it is built rather than once per process.
func (e environment) choose() func(*url.URL) (*url.URL, error) {
	return (&httpproxy.Config{HTTPSProxy: e.https.value, HTTPProxy: e.http.value, NoProxy: e.noProxy.value,
		CGI: e.cgi}).ProxyFunc()
}

// proxyFunc is a transport's Proxy function: Go's rule, except that a plain
// http:// request the rule would send through a proxy fails with
// ErrPlainHTTPThroughProxy.
func (e environment) proxyFunc() func(*http.Request) (*url.URL, error) {
	choose := e.choose()
	return func(r *http.Request) (*url.URL, error) {
		proxy, err := choose(r.URL)
		if err == nil && proxy != nil && r.URL.Scheme == schemeHTTP {
			return nil, ErrPlainHTTPThroughProxy
		}
		return proxy, err
	}
}

// parseProxy reads a proxy value as Go's rule does: a value that does not
// parse as a URL with a scheme and host is read again with "http://" before
// it. fellBack reports that the second reading was the one used. Go drops a
// value neither reading parses, which the error reports, and connects
// directly.
func parseProxy(value string) (u *url.URL, fellBack bool, err error) {
	u, err = url.Parse(value)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if again, againErr := url.Parse("http://" + value); againErr == nil {
			return again, true, nil
		}
	}
	return u, false, err
}

// checkProxy refuses a proxy value Go would drop, one Go would read as a
// proxy other than the one written, and one whose scheme is not http or
// https, which includes SOCKS. Its errors name the variable and never the
// value, which can hold a password.
func checkProxy(s proxySetting) (*url.URL, error) {
	if s.value == "" {
		return nil, nil
	}
	const write = "Set it to http://HOST:PORT or https://HOST:PORT, with any special character in a password " +
		"(such as # / ? or a space) percent-encoded (%%23, %%2F, %%3F, %%20)"
	u, fellBack, err := parseProxy(s.value)
	if err != nil {
		return nil, fmt.Errorf("%s is not a URL Go can use as a proxy; Go would ignore it and connect directly. "+write, s.name)
	}
	// A value that names a scheme but parsed only with "http://" in front,
	// and one with no host or only "http" or "https" for a host, is a proxy
	// Go would build from the wrong text: a call through it fails to dial.
	if (fellBack && strings.Contains(s.value, "://")) || u.Hostname() == "" ||
		u.Hostname() == schemeHTTP || u.Hostname() == schemeHTTPS {
		return nil, fmt.Errorf("%s is not a proxy URL, and Go would not use it as written: it would read it as a proxy "+
			"with no host or at a different address, not connect directly, so every proxied call would fail. "+write, s.name)
	}
	if u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS {
		return nil, fmt.Errorf("%s names a %q proxy; only http and https proxies are supported", s.name, u.Scheme)
	}
	return u, nil
}

// describe is a proxy URL's scheme, host and port, never its user
// information or path.
func describe(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{schemeHTTP: "80", schemeHTTPS: "443"}[u.Scheme]
	}
	return u.Scheme + "://" + net.JoinHostPort(u.Hostname(), port)
}

// Check reads the proxy variables, refuses a value either gateway could not
// honour exactly, and describes the effective proxies by scheme, host and
// port only, for the start-up log and sproozi service status. With no
// proxy set it describes that.
func Check() (string, error) {
	e := readEnvironment()
	httpsProxy, err := checkProxy(e.https)
	if err != nil {
		return "", err
	}
	httpProxy, err := checkProxy(e.http)
	if err != nil {
		return "", err
	}
	if httpsProxy == nil && httpProxy == nil {
		return "no proxy (" + HTTPSProxyEnv + " and " + HTTPProxyEnv + " are unset)", nil
	}
	parts := make([]string, 0, 3)
	for _, p := range []struct {
		setting proxySetting
		url     *url.URL
	}{{e.https, httpsProxy}, {e.http, httpProxy}} {
		if p.url == nil {
			parts = append(parts, p.setting.name+" unset")
			continue
		}
		parts = append(parts, p.setting.name+" "+describe(p.url))
	}
	noProxy := "unset"
	if e.noProxy.value != "" {
		noProxy = strings.Join(strings.Fields(strings.ReplaceAll(e.noProxy.value, ",", " ")), ",")
	}
	parts = append(parts, e.noProxy.name+" "+noProxy)
	return strings.Join(parts, ", "), nil
}

// CheckAPIHost refuses a Kubernetes API host that the environment would
// send through a proxy. The Kubernetes gateway authenticates every sandbox
// and keeps its budget ledger through that API, so it does not leave that
// to a proxy by accident; the error names the variable and the host to add
// to NO_PROXY. It never repeats a proxy URL, which can hold a password.
//
// It reads config.Host as client-go does (rest.DefaultServerUrlFor: a host
// without a scheme is https when the config has a CA, a client certificate
// or Insecure, else http), and passes when no proxy applies: none is set, or
// the config names one itself, as a kubeconfig's proxy-url does, which the
// administrator chose and the clients keep.
func CheckAPIHost(config *rest.Config) error {
	e := readEnvironment()
	if config.Proxy != nil || (e.https.value == "" && e.http.value == "") {
		return nil
	}
	host := config.Host
	u, _, err := rest.DefaultServerUrlFor(config)
	if err != nil || u.Host == "" {
		return fmt.Errorf("the Kubernetes API host %q is not a URL", host)
	}
	proxy, err := e.choose()(u)
	if err != nil {
		return fmt.Errorf("the proxy for the Kubernetes API at %s cannot be chosen", host)
	}
	if proxy == nil {
		return nil
	}
	variable := e.https.name
	if u.Scheme == schemeHTTP {
		variable = e.http.name
	}
	return fmt.Errorf("%s is set and %s does not exclude the Kubernetes API at %s: add %s, or the cluster's "+
		"service address range, to %s", variable, NoProxyEnv, host, u.Hostname(), NoProxyEnv)
}
