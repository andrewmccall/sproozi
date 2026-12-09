package proxytransport

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"k8s.io/apimachinery/pkg/api/equality"
)

const (
	testServiceAuthority = "service.test:443"
)

const (
	testProxyAuthorization = "Bearer token"
	testServiceHost        = "service.test"
)

type pipeResponseWriter struct {
	header http.Header
	conn   net.Conn
}

func (w *pipeResponseWriter) Header() http.Header { return w.header }
func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	return w.conn.Write(p)
}
func (w *pipeResponseWriter) WriteHeader(int) {}
func (w *pipeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: testServiceHost}, DNSNames: []string{testServiceHost}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func onlyTestService(authority string) bool { return authority == testServiceAuthority }

func testIdentity() *gateway.ExecutionGrant {
	return &gateway.ExecutionGrant{Authority: gateway.Reference{Backend: gateway.BackendKubernetes, Name: "run-sa", Namespace: "agents", UID: "sa-uid"},
		Execution: gateway.Reference{Backend: gateway.BackendKubernetes, UID: "test-execution"},
		Template:  gateway.TemplateSnapshot{Name: "test-template"},
		Policy:    gateway.PolicySnapshot{Name: "test-policy"}}
}

type proxySession struct {
	client    net.Conn
	serveDone chan struct{}
}

func startProxySession(t *testing.T, g *Gateway, auth string) proxySession {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	request := &http.Request{Method: http.MethodConnect, Host: testServiceAuthority, URL: &url.URL{Host: testServiceAuthority}, Header: http.Header{proxyAuthorizationHeader: []string{auth}}}
	writer := &pipeResponseWriter{header: make(http.Header), conn: serverConn}
	done := make(chan struct{})
	go func() { defer close(done); g.ServeHTTP(writer, request) }()
	clientReader := bufio.NewReader(clientConn)
	if _, err := clientReader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if _, err := clientReader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	tlsClient := tls.Client(&bufferedConn{Conn: clientConn, reader: clientReader}, &tls.Config{InsecureSkipVerify: true, ServerName: testServiceHost, MinVersion: tls.VersionTLS12})
	if err := tlsClient.Handshake(); err != nil {
		t.Fatal(err)
	}
	return proxySession{client: tlsClient, serveDone: done}
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func TestGatewayProxyTokenModes(t *testing.T) {
	identity := testIdentity()
	cert := testCertificate(t)
	for _, tc := range []struct{ name, auth string }{
		{"bearer", testProxyAuthorization},
		{"basic", "Basic " + base64.StdEncoding.EncodeToString([]byte("sproozi:token"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *gateway.ExecutionGrant
			g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: cert}, Authenticate: func(_ context.Context, token string) (*gateway.ExecutionGrant, error) {
				if token != "token" {
					t.Fatalf("token = %q", token)
				}
				return identity, nil
			}, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ = gateway.IdentityFromContext(r.Context())
				if r.Header.Get("Authorization") != "" || r.Header.Get(proxyAuthorizationHeader) != "" || r.Header.Get("Cookie") != "" {
					t.Error("proxy credentials reached semantic handler")
				}
				_, _ = io.WriteString(w, "ok")
			}), AllowedAuthority: onlyTestService, RevocationInterval: 20 * time.Millisecond, SessionLifetime: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			s := startProxySession(t, g, tc.auth)
			defer func() { _ = s.client.Close() }()
			if _, err := io.WriteString(s.client, "GET / HTTP/1.1\r\nHost: service.test\r\nAuthorization: Bearer upstream\r\nProxy-Authorization: Basic leaked\r\nCookie: session=leaked\r\nConnection: close\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(s.client), nil)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", response.StatusCode)
			}
			if got == identity || !equality.Semantic.DeepEqual(got, identity) {
				t.Fatal("handler did not receive authenticated identity")
			}
		})
	}
}

// Only a route that forwards the harness's own provider credential keeps the
// client's Authorization header (ADR 0047); proxy credentials and cookies
// never pass.
func TestOnlyAProviderCredentialRouteKeepsAuthorization(t *testing.T) {
	for _, forwards := range []bool{false, true} {
		var authorization, proxyAuthorization, cookie string
		g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)},
			Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return testIdentity(), nil },
			Revalidate:   func(context.Context, *gateway.ExecutionGrant) error { return nil },
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authorization, proxyAuthorization, cookie = r.Header.Get("Authorization"), r.Header.Get(proxyAuthorizationHeader), r.Header.Get("Cookie")
			}),
			AllowedAuthority:   onlyTestService,
			ProviderCredential: func(authority, _ string) bool { return forwards && authority == testServiceAuthority },
			RevocationInterval: 20 * time.Millisecond, SessionLifetime: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		s := startProxySession(t, g, testProxyAuthorization)
		if _, err = io.WriteString(s.client, "GET / HTTP/1.1\r\nHost: service.test\r\nAuthorization: Bearer harness-own\r\nProxy-Authorization: Basic leaked\r\nCookie: session=leaked\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if _, err = http.ReadResponse(bufio.NewReader(s.client), nil); err != nil {
			t.Fatal(err)
		}
		_ = s.client.Close()
		want := ""
		if forwards {
			want = "Bearer harness-own"
		}
		if authorization != want || proxyAuthorization != "" || cookie != "" {
			t.Fatalf("forwards=%v: authorization=%q proxy=%q cookie=%q", forwards, authorization, proxyAuthorization, cookie)
		}
	}
}

func TestStandardClientUsesTLSAuthenticatedProxyAndInspectedTLS(t *testing.T) {
	for _, host := range []string{testServiceHost, "service.test:8443"} {
		t.Run(host, func(t *testing.T) {
			identity := testIdentity()
			var gotHost string
			g, err := New(Config{
				AllowedAuthority: func(authority string) bool {
					return authority == testServiceAuthority || authority == "service.test:8443"
				},
				Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)},
				Authenticate: func(_ context.Context, token string) (*gateway.ExecutionGrant, error) {
					if token != "token" {
						t.Fatalf("token = %q", token)
					}
					return identity, nil
				},
				Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil },
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotHost = r.Host
					_, _ = io.WriteString(w, "inspected")
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			proxy := httptest.NewUnstartedServer(g)
			proxy.EnableHTTP2 = false
			proxy.StartTLS()
			defer proxy.Close()
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxyURL.User = url.UserPassword("sproozi", "token")
			client := &http.Client{Transport: &http.Transport{
				Proxy:             http.ProxyURL(proxyURL),
				ForceAttemptHTTP2: false,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
			}}
			response, err := client.Get("https://" + host + "/demo")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK || string(body) != "inspected" || gotHost != host {
				t.Fatalf("status/body/host = %d/%q/%q", response.StatusCode, body, gotHost)
			}
		})
	}
}

func TestGatewayDeniesUnknownHostAndSNIMismatchWithoutHandler(t *testing.T) {
	called := 0
	identity := testIdentity()
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called++ }), AllowedAuthority: onlyTestService})
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"unknown.test:443", "service.test:80"} {
		server, client := net.Pipe()
		w := &pipeResponseWriter{header: make(http.Header), conn: server}
		r := &http.Request{Method: http.MethodConnect, Host: host, URL: &url.URL{Host: host}, Header: http.Header{proxyAuthorizationHeader: []string{testProxyAuthorization}}}
		go g.ServeHTTP(w, r)
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		line, _ := bufio.NewReader(client).ReadString('\n')
		if !strings.Contains(line, "unsupported destination") {
			t.Fatalf("host %s response = %q", host, line)
		}
		_ = client.Close()
	}
	if called != 0 {
		t.Fatalf("handler calls = %d", called)
	}
}

type auditRecorder struct {
	mu     sync.Mutex
	events []audit.Event
}

func (r *auditRecorder) Log(e audit.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *auditRecorder) snapshot() []audit.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.Event(nil), r.events...)
}

// A destination denial is attributable only after authentication; without a
// valid identity the gateway records nothing and reveals no routing.
func TestGatewayAuditsAuthenticatedUnknownDestination(t *testing.T) {
	identity := testIdentity()
	for _, tc := range []struct {
		name, auth, response string
		authenticate         error
		audited              bool
	}{
		{name: "authenticated", auth: testProxyAuthorization, response: "unsupported destination", audited: true},
		{name: "missing identity", response: "gateway identity required"},
		{name: "invalid identity", auth: testProxyAuthorization, authenticate: gateway.ErrTokenInvalid, response: "invalid gateway identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &auditRecorder{}
			g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)},
				Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) {
					if tc.authenticate != nil {
						return nil, tc.authenticate
					}
					return identity, nil
				},
				Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil },
				Handler:    http.NotFoundHandler(), AllowedAuthority: onlyTestService, AuditLogger: recorder})
			if err != nil {
				t.Fatal(err)
			}
			server, client := net.Pipe()
			w := &pipeResponseWriter{header: make(http.Header), conn: server}
			header := http.Header{}
			if tc.auth != "" {
				header.Set(proxyAuthorizationHeader, tc.auth)
			}
			r := &http.Request{Method: http.MethodConnect, Host: "docs.example.com:443", URL: &url.URL{Host: "docs.example.com:443"}, Header: header}
			done := make(chan struct{})
			go func() { g.ServeHTTP(w, r); close(done) }()
			_ = client.SetReadDeadline(time.Now().Add(time.Second))
			if body, _ := io.ReadAll(client); !strings.Contains(string(body), tc.response) {
				t.Fatalf("response = %q, want %q", body, tc.response)
			}
			<-done
			events := recorder.snapshot()
			if !tc.audited {
				if len(events) != 0 {
					t.Fatalf("unauthenticated request audited: %+v", events)
				}
				return
			}
			if len(events) != 1 || events[0].Allowed || events[0].RunUID != "test-execution" ||
				events[0].Operation != "CONNECT docs.example.com:443" || events[0].DenyReason == "" || events[0].Outcome != audit.RefusedPolicy {
				t.Fatalf("audit = %+v", events)
			}
		})
	}
}

func TestGatewayRejectsAuthorityDisagreementAndSNI(t *testing.T) {
	identity := testIdentity()
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.NotFoundHandler(), AllowedAuthority: onlyTestService})
	if err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	w := &pipeResponseWriter{header: make(http.Header), conn: server}
	r := &http.Request{Method: http.MethodConnect, Host: testServiceAuthority, URL: &url.URL{Host: "other.test:443"}, Header: http.Header{proxyAuthorizationHeader: []string{testProxyAuthorization}}}
	go g.ServeHTTP(w, r)
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if body, _ := io.ReadAll(client); !strings.Contains(string(body), "unsupported destination") {
		t.Fatalf("authority disagreement response = %q", body)
	}
	_ = client.Close()

	server, client = net.Pipe()
	w = &pipeResponseWriter{header: make(http.Header), conn: server}
	r = &http.Request{Method: http.MethodConnect, Host: testServiceAuthority, URL: &url.URL{Host: testServiceAuthority}, Header: http.Header{proxyAuthorizationHeader: []string{testProxyAuthorization}}}
	go g.ServeHTTP(w, r)
	reader := bufio.NewReader(client)
	_, _ = reader.ReadString('\n')
	_, _ = reader.ReadString('\n')
	tlsClient := tls.Client(&bufferedConn{Conn: client, reader: reader}, &tls.Config{InsecureSkipVerify: true, ServerName: "other.test"})
	if err := tlsClient.Handshake(); err == nil {
		t.Fatal("SNI mismatch unexpectedly succeeded")
	}
	_ = client.Close()
}

func TestGatewaySessionLifetimeClosesConnection(t *testing.T) {
	identity := testIdentity()
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.NotFoundHandler(), AllowedAuthority: onlyTestService, SessionLifetime: time.Second, RevocationInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s := startProxySession(t, g, testProxyAuthorization)
	defer func() { _ = s.client.Close() }()
	_ = s.client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := s.client.Read(buf); err == nil {
		t.Fatal("session remained open after lifetime")
	}
	select {
	case <-s.serveDone:
	case <-time.After(time.Second):
		t.Fatal("gateway ServeHTTP did not return after lifetime")
	}
}

// A request still running near the connection's lifetime ends first, so its
// handler's reply reaches the harness, and the gateway logs why.
func TestGatewayRequestEndsBeforeConnectionLifetime(t *testing.T) {
	logs := &lockedBuffer{}
	identity := testIdentity()
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		http.Error(w, "upstream request failed", http.StatusBadGateway)
	}), AllowedAuthority: onlyTestService, SessionLifetime: time.Second, RevocationInterval: 20 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s := startProxySession(t, g, testProxyAuthorization)
	defer func() { _ = s.client.Close() }()
	_ = s.client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = io.WriteString(s.client, "GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(s.client), nil)
	if err != nil {
		t.Fatalf("request cut without a reply: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", response.StatusCode)
	}
	<-s.serveDone
	if got := logs.String(); !strings.Contains(got, "Ended inspected request at connection lifetime") || !strings.Contains(got, "execution=test-execution") {
		t.Fatalf("logs = %q", got)
	}
}

// A request that arrives after the request deadline gets a retryable reply
// that closes the connection, not a cancelled model call.
//
// The session runs in a synctest bubble over net.Pipe, so its clock moves
// only while every goroutine waits: the request arrives 50ms after the
// request deadline (750ms) and 200ms before the lifetime (1s) however slow
// the machine, where a real sleep could overshoot the lifetime. A bubble
// that stops making progress is reported on real time (testutil.WatchBubble).
func TestGatewayRequestAfterDeadlineAsksForANewConnection(t *testing.T) {
	certificate := testCertificate(t)
	watch := testutil.WatchBubble(t, "the late request's reply and the session's end did not come")
	defer watch.End()
	synctest.Test(t, func(t *testing.T) {
		identity := testIdentity()
		g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: certificate}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler reached after the request deadline")
		}), AllowedAuthority: onlyTestService, SessionLifetime: time.Second, RevocationInterval: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		s := startProxySession(t, g, testProxyAuthorization)
		defer func() { _ = s.client.Close() }()
		time.Sleep(800 * time.Millisecond) // past the request deadline at 750ms
		_ = s.client.SetDeadline(time.Now().Add(time.Second))
		if _, err = io.WriteString(s.client, "GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(bufio.NewReader(s.client), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable || !response.Close ||
			string(body) != "gateway connection reached its lifetime; open a new connection and retry\n" {
			t.Fatalf("status = %d, close = %v, body = %q", response.StatusCode, response.Close, body)
		}
		<-s.serveDone
	})
}

// An idle reused connection closes at the request deadline, before its
// lifetime, so the client's next request opens a new one.
//
// The session runs in a synctest bubble over net.Pipe, so the handshake and
// the request take no time on its clock and the close comes at exactly the
// request deadline; on real time a slow handshake counted towards the 400ms
// between the request deadline and the old bound. A bubble that stops making
// progress is reported on real time (testutil.WatchBubble).
func TestGatewayIdleConnectionClosesAtRequestDeadline(t *testing.T) {
	certificate := testCertificate(t)
	watch := testutil.WatchBubble(t, "the idle connection did not close and the session did not end")
	defer watch.End()
	synctest.Test(t, func(t *testing.T) {
		identity := testIdentity()
		g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: certificate}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error { return nil }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}), AllowedAuthority: onlyTestService, SessionLifetime: 2 * time.Second, RevocationInterval: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		s := startProxySession(t, g, testProxyAuthorization)
		defer func() { _ = s.client.Close() }()
		_ = s.client.SetDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(s.client)
		if _, err = io.WriteString(s.client, "GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent || response.Close {
			t.Fatalf("status = %d, close = %v", response.StatusCode, response.Close)
		}
		if _, err = reader.ReadByte(); err == nil {
			t.Fatal("idle connection stayed open")
		}
		// The request deadline is 1.5s; the connection lifetime is 2s.
		if closed := time.Since(started); closed != 1500*time.Millisecond {
			t.Fatalf("idle connection closed after %v, not at the request deadline of 1.5s", closed)
		}
		<-s.serveDone
	})
}

func TestRequestBoundFitsInsideConnectionLifetime(t *testing.T) {
	if MaxRequestDuration+ResponseMargin != MaxSessionLifetime || MaxRequestDuration != 290*time.Second {
		t.Fatalf("request bound %v, margin %v, lifetime %v", MaxRequestDuration, ResponseMargin, MaxSessionLifetime)
	}
}

func TestGatewayRevocationClosesActiveSession(t *testing.T) {
	var mu sync.Mutex
	revoked := false
	identity := testIdentity()
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)}, Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return identity, nil }, Revalidate: func(context.Context, *gateway.ExecutionGrant) error {
		mu.Lock()
		defer mu.Unlock()
		if revoked {
			return fmt.Errorf("revoked")
		}
		return nil
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }), AllowedAuthority: onlyTestService, RevocationInterval: 20 * time.Millisecond, SessionLifetime: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	s := startProxySession(t, g, testProxyAuthorization)
	mu.Lock()
	revoked = true
	mu.Unlock()
	_ = s.client.SetReadDeadline(time.Now().Add(time.Second))
	for {
		_, err = s.client.Write([]byte("GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"))
		if err != nil {
			break
		}
		buf := make([]byte, 1)
		if _, err = s.client.Read(buf); err != nil {
			break
		}
	}
	select {
	case <-s.serveDone:
	case <-time.After(time.Second):
		t.Fatal("session did not close after revocation")
	}
}

// A header past the inspected server's limit is refused by Go's server before
// any handler runs, so LeakGuard never stores a value larger than that limit.
func TestOversizedHeaderNeverReachesTheHandler(t *testing.T) {
	reached := false
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)},
		Authenticate:     func(context.Context, string) (*gateway.ExecutionGrant, error) { return testIdentity(), nil },
		Revalidate:       func(context.Context, *gateway.ExecutionGrant) error { return nil },
		Handler:          http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }),
		AllowedAuthority: onlyTestService})
	if err != nil {
		t.Fatal(err)
	}
	s := startProxySession(t, g, testProxyAuthorization)
	defer func() { _ = s.client.Close() }()
	_ = s.client.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		_, _ = io.WriteString(s.client, "POST /v1/messages HTTP/1.1\r\nHost: "+testServiceHost+
			"\r\nX-Api-Key: "+strings.Repeat("k", 40<<10)+"\r\nContent-Length: 0\r\n\r\n")
	}()
	response, err := http.ReadResponse(bufio.NewReader(s.client), nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusRequestHeaderFieldsTooLarge || reached {
		t.Fatalf("status=%d handlerReached=%v", response.StatusCode, reached)
	}
}
