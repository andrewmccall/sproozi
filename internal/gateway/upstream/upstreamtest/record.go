// Package upstreamtest records the settings of the gateways' outgoing HTTP
// clients, so a change to how one is built shows as a diff of a recorded
// file. It is test support: only tests import it.
package upstreamtest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// ProbeProxy is the proxy the child process's environment names in
// HTTPS_PROXY and HTTP_PROXY. Nothing listens there; a client's Proxy
// function is only called, never used to dial.
const ProbeProxy = "http://proxy.invalid:3128"

// ProbeTarget is the request each client's Proxy function is asked about.
const ProbeTarget = "https://example.com/"

// Header is the first line of every record: what its fields are, and what
// recording does to the recorded transport.
const Header = "# One line per outgoing client (upstreamtest.Describe). alpn= is what a TLS " +
	"connection would offer once Go has decided whether the transport speaks HTTP/2; recording it " +
	"clones the transport, and Clone makes that decision on the recorded transport too, as its first " +
	"request would."

// defaultChildTimeout bounds the child process when the test has no deadline.
const defaultChildTimeout = 2 * time.Minute

const (
	childEnv   = "SPROOZI_UPSTREAM_PROXY_PROBE"
	linePrefix = "upstream-client: "
	probeLine  = "upstream-probe: "
)

// proxyVariables are the variables Go's proxy function reads, in both
// spellings, and REQUEST_METHOD, whose presence makes it ignore HTTP_PROXY.
var proxyVariables = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy",
	"NO_PROXY", "no_proxy", "REQUEST_METHOD"}

// Client is one outgoing client, named as the design inventory names it
// (docs/impl/2026-11-25-gateway-proxy/design.md, section 1). Client is the
// client production builds. A client that production builds per call around
// a transport it keeps sets Transport instead, and its line records only the
// transport.
type Client struct {
	Name      string
	Client    *http.Client
	Transport http.RoundTripper
}

// Record returns one line per client that build returns, as built in a
// child test process whose environment sets HTTPS_PROXY and HTTP_PROXY to
// ProbeProxy and clears NO_PROXY. http.ProxyFromEnvironment reads the
// environment once per process, so a t.Setenv in this process could come
// after another test fixed it; a fresh process reads ProbeProxy on its first
// call. The child's environment is its own: nothing is set in this process.
//
// t must be a top-level test: the child runs that test alone. In the child,
// Record prints the lines and skips the test. The child gets the parent's
// remaining time as its own -test.timeout and is killed when that passes,
// so a parent that times out leaves no child running. The first line
// returned is Header.
func Record(t *testing.T, build func(t *testing.T) []Client) []string {
	t.Helper()
	if os.Getenv(childEnv) == "1" {
		req, err := http.NewRequest(http.MethodGet, ProbeTarget, nil)
		if err != nil {
			t.Fatal(err)
		}
		u, err := http.ProxyFromEnvironment(req)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%senvironment proxy %v\n", probeLine, u)
		for _, c := range build(t) {
			fmt.Println(linePrefix + Describe(t, c))
		}
		t.Skip("proxy probe child: lines printed")
	}
	if strings.Contains(t.Name(), "/") {
		t.Fatalf("Record runs %s alone in a child process; call it from a top-level test", t.Name())
	}
	remaining := defaultChildTimeout
	if deadline, ok := t.Deadline(); ok {
		remaining = time.Until(deadline) - time.Second
	}
	if remaining <= 0 {
		t.Fatal("no time left to run the proxy probe child")
	}
	ctx, cancel := context.WithTimeout(t.Context(), remaining)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1",
		"-test.timeout="+remaining.String())
	child.Env = childEnvironment()
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	if err := child.Run(); err != nil {
		t.Fatalf("proxy probe child: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	lines := []string{Header}
	probed := false
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if rest, ok := strings.CutPrefix(line, probeLine); ok {
			if rest != "environment proxy "+ProbeProxy {
				t.Fatalf("the child's environment proxy is not the probe's: %s", rest)
			}
			probed = true
		}
		if rest, ok := strings.CutPrefix(line, linePrefix); ok {
			lines = append(lines, rest)
		}
	}
	if !probed || len(lines) == 1 {
		t.Fatalf("proxy probe child printed no record:\n%s", stdout.String())
	}
	return lines
}

// childEnvironment is this process's environment without any proxy
// variable, plus the probe's proxy and the child marker.
func childEnvironment() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(proxyVariables, func(v string) bool { return strings.EqualFold(v, name) }) {
			env = append(env, kv)
		}
	}
	return append(env, "HTTPS_PROXY="+ProbeProxy, "HTTP_PROXY="+ProbeProxy, childEnv+"=1")
}

// Describe is one client's line: its name, then the client's settings, then
// the settings of the *http.Transport innermost in its round-trippers. It
// fails t on a setting it cannot read truthfully.
func Describe(t testing.TB, c Client) string {
	t.Helper()
	fields := []string{c.Name}
	rt := c.Transport
	if c.Client != nil {
		fields = append(fields, describeClient(c.Client)...)
		rt = c.Client.Transport
	} else {
		fields = append(fields, "client=per-call")
	}
	var wrappers []string
	for {
		w, ok := rt.(interface{ WrappedRoundTripper() http.RoundTripper })
		if !ok {
			break
		}
		wrappers = append(wrappers, fmt.Sprintf("%T", rt))
		rt = w.WrappedRoundTripper()
	}
	if len(wrappers) != 0 {
		fields = append(fields, "wrappers="+strings.Join(wrappers, ","))
	}
	switch transport := rt.(type) {
	case nil:
		if c.Client == nil {
			t.Fatalf("%s: no transport to describe", c.Name)
		}
		fields = append(fields, "transport=nil(http.DefaultTransport)")
	case *http.Transport:
		fields = append(fields, describeTransport(t, transport)...)
	default:
		fields = append(fields, fmt.Sprintf("transport=%T", rt))
	}
	return strings.Join(fields, " ")
}

func describeClient(c *http.Client) []string {
	redirects := "follow"
	if c.CheckRedirect != nil {
		req, _ := http.NewRequest(http.MethodGet, ProbeTarget, nil)
		switch err := c.CheckRedirect(req, []*http.Request{req}); err {
		case nil:
			redirects = "follow(func)"
		case http.ErrUseLastResponse:
			redirects = "refused(last-response)"
		default:
			redirects = "refused(error)"
		}
	}
	return []string{"call=" + duration(c.Timeout), "redirects=" + redirects, "jar=" + set(c.Jar != nil)}
}

func describeTransport(tb testing.TB, t *http.Transport) []string {
	tb.Helper()
	return []string{
		"proxy=" + proxy(t),
		"proxy-connect-header=" + set(t.ProxyConnectHeader != nil || t.GetProxyConnectHeader != nil),
		"dial=" + dialer(tb, t.DialContext),
		// DialTLS is deprecated but, set, still dials.
		"dial-tls=" + set(t.DialTLSContext != nil || t.DialTLS != nil), //nolint:staticcheck
		"tls-handshake=" + duration(t.TLSHandshakeTimeout),
		"header=" + duration(t.ResponseHeaderTimeout),
		"expect-continue=" + duration(t.ExpectContinueTimeout),
		"idle=" + duration(t.IdleConnTimeout),
		fmt.Sprintf("max-idle=%d", t.MaxIdleConns),
		fmt.Sprintf("max-idle-per-host=%d", t.MaxIdleConnsPerHost),
		fmt.Sprintf("max-conns-per-host=%d", t.MaxConnsPerHost),
		fmt.Sprintf("disable-keep-alives=%t", t.DisableKeepAlives),
		fmt.Sprintf("disable-compression=%t", t.DisableCompression),
		fmt.Sprintf("max-response-header-bytes=%d", t.MaxResponseHeaderBytes),
		fmt.Sprintf("buffers=%d/%d", t.WriteBufferSize, t.ReadBufferSize),
		fmt.Sprintf("force-h2=%t", t.ForceAttemptHTTP2),
		"protocols=" + protocols(t),
		"tls-next-proto=" + set(t.TLSNextProto != nil),
		"alpn=" + alpn(t),
		"tls=" + tlsConfig(t.TLSClientConfig),
	}
}

// proxy calls the transport's Proxy function for ProbeTarget: nil is no
// function, "none(func)" a function that chose no proxy, "env" the probe's
// proxy from the child's environment.
func proxy(t *http.Transport) string {
	if t.Proxy == nil {
		return "nil"
	}
	req, _ := http.NewRequest(http.MethodGet, ProbeTarget, nil)
	u, err := t.Proxy(req)
	switch {
	case err != nil:
		return "error"
	case u == nil:
		return "none(func)"
	case u.String() == ProbeProxy:
		return "env"
	default:
		return "other"
	}
}

// alpn is what a TLS connection of this transport would offer: a clone of
// it takes the transport's HTTP/2 decision (CloseIdleConnections runs it),
// which leaves "h2" in its TLS NextProtos when HTTP/2 is available.
func alpn(t *http.Transport) string {
	clone := t.Clone()
	clone.CloseIdleConnections()
	if clone.TLSClientConfig == nil || len(clone.TLSClientConfig.NextProtos) == 0 {
		return "none"
	}
	return strings.Join(clone.TLSClientConfig.NextProtos, ",")
}

func protocols(t *http.Transport) string {
	if t.Protocols == nil {
		return "default"
	}
	return t.Protocols.String()
}

func tlsConfig(c *tls.Config) string {
	if c == nil {
		return "nil"
	}
	roots := "system"
	if c.RootCAs != nil {
		roots = "custom"
	}
	return strings.Join([]string{
		"min:" + tlsVersion(c.MinVersion), "max:" + tlsVersion(c.MaxVersion), "roots:" + roots,
		"server-name:" + valueOr(c.ServerName, "none"), fmt.Sprintf("insecure:%t", c.InsecureSkipVerify),
		fmt.Sprintf("certificates:%d", len(c.Certificates)),
		"client-certificate-func:" + set(c.GetClientCertificate != nil),
		"next-protos:" + valueOr(strings.Join(c.NextProtos, "+"), "none"),
	}, ",")
}

func tlsVersion(v uint16) string {
	if v == 0 {
		return "default"
	}
	return strings.TrimPrefix(tls.VersionName(v), "TLS ")
}

// dialMethod is the code pointer of a (*net.Dialer).DialContext method
// value, the dial function of http.DefaultTransport and of client-go's
// transports. Every method value of that method shares it.
var dialMethod = reflect.ValueOf((&net.Dialer{}).DialContext).Pointer()

// maxDialSetting bounds a plausible dial timeout or keep-alive; a larger
// value means the read went wrong.
const maxDialSetting = 10 * time.Minute

// dialer names a dial function. For a (*net.Dialer).DialContext method value,
// recognised by its code pointer, it reads the bound dialer's timeout and
// keep-alive: a method value is a closure whose first word is the code
// pointer and whose second is the receiver. It fails t if the closure's
// code pointer is not the one it checked, or a value is implausible. Any
// other function is named by its symbol, whose settings cannot be read.
func dialer(t testing.TB, f func(context.Context, string, string) (net.Conn, error)) string {
	t.Helper()
	if f == nil {
		return "nil(zero net.Dialer: no timeout, keep-alive 15s)"
	}
	code := reflect.ValueOf(f).Pointer()
	if code != dialMethod {
		return runtime.FuncForPC(code).Name()
	}
	closure := *(**struct {
		code uintptr
		d    *net.Dialer
	})(unsafe.Pointer(&f))
	if closure.code != dialMethod || closure.d == nil {
		t.Fatalf("dial function %s is not laid out as a (*net.Dialer).DialContext method value",
			runtime.FuncForPC(code).Name())
	}
	for _, d := range []time.Duration{closure.d.Timeout, closure.d.KeepAlive} {
		if d < -1 || d > maxDialSetting {
			t.Fatalf("dialer setting %v is implausible: the read did not find a net.Dialer", d)
		}
	}
	return fmt.Sprintf("net.Dialer(timeout:%s,keep-alive:%s)", duration(closure.d.Timeout), duration(closure.d.KeepAlive))
}

// RoundTripperField returns the http.RoundTripper held in the unexported
// field of the struct p points to. It reads a handler's transport that the
// package does not export, without changing the handler, and fails t when
// the field is missing, is not a RoundTripper or holds none.
func RoundTripperField(t testing.TB, p any, field string) http.RoundTripper {
	t.Helper()
	v := reflect.ValueOf(p)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		t.Fatalf("%T is not a pointer to a struct", p)
	}
	f := v.Elem().FieldByName(field)
	if !f.IsValid() {
		t.Fatalf("%T has no field %s", p, field)
	}
	value := reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
	rt, ok := value.(http.RoundTripper)
	if !ok || rt == nil {
		t.Fatalf("%T.%s holds %T, not an http.RoundTripper", p, field, value)
	}
	return rt
}

func duration(d time.Duration) string {
	if d == 0 {
		return "none"
	}
	return d.String()
}

func set(b bool) string {
	if b {
		return "set"
	}
	return "unset"
}

func valueOr(s, otherwise string) string {
	if s == "" {
		return otherwise
	}
	return s
}
