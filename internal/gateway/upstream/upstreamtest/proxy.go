package upstreamtest

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
)

// ClearProxyEnvironment unsets every variable the gateways' proxy rule
// reads, for a test binary's TestMain, so a developer's own HTTPS_PROXY
// never routes or changes a test. In the record's child process, whose
// environment names the probe's proxy on purpose, it does nothing.
func ClearProxyEnvironment() {
	if os.Getenv(childEnv) == "1" {
		return
	}
	for _, name := range upstream.ProxyVariables {
		_ = os.Unsetenv(name)
	}
}

// Connect is one CONNECT request a ConnectProxy received.
type Connect struct {
	// Authority is the host and port the client asked for.
	Authority string
	// Authorization is the Proxy-Authorization header the client sent.
	Authorization string
}

// ConnectProxy is a local proxy that accepts only CONNECT. It records each
// request, then answers it with Refuse when that is set, or tunnels it to
// Target whatever authority it names, so a client can ask for
// https://example.com/ and reach a local fixture without resolving or
// contacting example.com. A request other than CONNECT is recorded in
// Plain and refused.
type ConnectProxy struct {
	*httptest.Server
	Target string
	Refuse int

	mu       sync.Mutex
	connects []Connect
	plain    []string
}

// NewConnectProxy starts a plain-HTTP ConnectProxy that tunnels to target.
func NewConnectProxy(t testing.TB, target string) *ConnectProxy {
	t.Helper()
	p := &ConnectProxy{Target: target}
	p.Server = httptest.NewServer(p)
	t.Cleanup(p.Close)
	return p
}

// NewTLSConnectProxy starts a ConnectProxy that clients reach over TLS with
// certificate, an https:// proxy.
func NewTLSConnectProxy(t testing.TB, target string, certificate tls.Certificate) *ConnectProxy {
	t.Helper()
	p := &ConnectProxy{Target: target}
	p.Server = httptest.NewUnstartedServer(p)
	p.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	p.StartTLS()
	t.Cleanup(p.Close)
	return p
}

// ProxyURL is the proxy's URL with user information, as a proxy variable
// would name it.
func (p *ConnectProxy) ProxyURL(user, password string) string {
	u, _ := url.Parse(p.URL)
	if user != "" {
		u.User = url.UserPassword(user, password)
	}
	return u.String()
}

// Connects returns the CONNECT requests received so far.
func (p *ConnectProxy) Connects() []Connect {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Connect(nil), p.connects...)
}

// Plain returns the targets of non-CONNECT requests received so far.
func (p *ConnectProxy) Plain() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.plain...)
}

func (p *ConnectProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if r.Method != http.MethodConnect {
		p.plain = append(p.plain, r.URL.String())
		p.mu.Unlock()
		http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
		return
	}
	p.connects = append(p.connects, Connect{Authority: r.Host, Authorization: r.Header.Get("Proxy-Authorization")})
	refuse := p.Refuse
	p.mu.Unlock()
	if refuse != 0 {
		w.WriteHeader(refuse)
		return
	}
	origin, err := net.Dial("tcp", p.Target)
	if err != nil {
		http.Error(w, "target unreachable", http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = origin.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = origin.Close()
		return
	}
	_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() {
		_, _ = io.Copy(origin, buffered)
		_ = origin.Close()
	}()
	_, _ = io.Copy(client, origin)
	_ = client.Close()
}
