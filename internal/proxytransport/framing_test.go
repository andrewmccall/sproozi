package proxytransport

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

// handlerView is what the handler behind the transport saw of one request.
type handlerView struct {
	contentLength    int64
	transferEncoding []string
	trailer          http.Header
	body             string
}

// framingGateway serves one inspected host, recording what its handler sees
// and what it audits.
func framingGateway(t *testing.T) (*Gateway, *auditRecorder, func() []handlerView) {
	t.Helper()
	var mu sync.Mutex
	var seen []handlerView
	recorder := &auditRecorder{}
	g, err := New(Config{Certificates: map[string]tls.Certificate{testServiceHost: testCertificate(t)},
		Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return testIdentity(), nil },
		Revalidate:   func(context.Context, *gateway.ExecutionGrant) error { return nil },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			seen = append(seen, handlerView{r.ContentLength, r.TransferEncoding, r.Trailer, string(body)})
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}), AllowedAuthority: onlyTestService, AuditLogger: recorder})
	if err != nil {
		t.Fatal(err)
	}
	return g, recorder, func() []handlerView {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

func sendRaw(t *testing.T, g *Gateway, raw string) (int, string) {
	t.Helper()
	s := startProxySession(t, g, testProxyAuthorization)
	defer func() { _ = s.client.Close() }()
	_ = s.client.SetDeadline(time.Now().Add(5 * time.Second))
	go func() { _, _ = io.WriteString(s.client, raw) }()
	response, err := http.ReadResponse(bufio.NewReader(s.client), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// git sends a push whose pack exceeds http.postBuffer (1 MiB by default) with
// Transfer-Encoding: chunked. The handler reads the decoded body and sees none
// of the client's framing, so no handler can pass it on to an upstream. A
// Content-Length sent beside chunked is dropped by Go's server.
func TestChunkedBodyReachesTheHandlerWithoutTheClientsFraming(t *testing.T) {
	g, _, seen := framingGateway(t)
	for name, framing := range map[string]string{
		"chunked":                     "Transfer-Encoding: chunked\r\n",
		"chunked with Content-Length": "Transfer-Encoding: chunked\r\nContent-Length: 2\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			status, body := sendRaw(t, g, "POST /owner/repo.git/git-receive-pack HTTP/1.1\r\nHost: "+testServiceHost+
				"\r\nContent-Type: application/x-git-receive-pack-request\r\n"+framing+"\r\n4\r\nPACK\r\n6\r\nopaque\r\n0\r\n\r\n")
			views := seen()
			if status != http.StatusOK || len(views) != 1 {
				t.Fatalf("status=%d body=%q, handler saw %d requests", status, body, len(views))
			}
			if v := views[0]; v.body != "PACKopaque" || v.contentLength != -1 || v.transferEncoding != nil || v.trailer != nil {
				t.Fatalf("handler saw %+v", v)
			}
		})
	}
}

// Each request form the transport does not serve is refused before the
// handler, recorded with a reason that names what was unsupported.
func TestUnsupportedInspectedRequestsAreRefusedAndRecorded(t *testing.T) {
	g, recorder, seen := framingGateway(t)
	host := "Host: " + testServiceHost + "\r\n"
	const chunked = "Transfer-Encoding: chunked\r\n\r\n4\r\nPACK\r\n0\r\n\r\n"
	for _, tc := range []struct{ name, raw, reason string }{
		{"declared trailer", "POST /x HTTP/1.1\r\n" + host + "Transfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n" +
			"4\r\nPACK\r\n0\r\nX-Checksum: 1\r\n\r\n", unsupportedTrailers},
		{"protocol upgrade", "GET /x HTTP/1.1\r\n" + host + "Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			unsupportedUpgrade},
		{"absolute target", "GET https://" + testServiceHost + "/x HTTP/1.1\r\n" + host + "\r\n", unsupportedTarget},
		{"another host", "GET /x HTTP/1.1\r\nHost: other.test\r\n\r\n", unsupportedHost},
		{"CONNECT", "CONNECT other.test:443 HTTP/1.1\r\nHost: other.test:443\r\n\r\n",
			unsupportedHost},
		{"CONNECT to the same host", "CONNECT " + testServiceAuthority + " HTTP/1.1\r\nHost: " + testServiceAuthority + "\r\n\r\n",
			unsupportedConnect},
		// Accepting chunked bodies changes none of the other refusals.
		{"chunked to another host", "POST /x HTTP/1.1\r\nHost: other.test\r\n" + chunked,
			unsupportedHost},
		{"chunked CONNECT", "CONNECT " + testServiceAuthority + " HTTP/1.1\r\nHost: " + testServiceAuthority + "\r\n" + chunked,
			unsupportedConnect},
		{"chunked upgrade", "POST /x HTTP/1.1\r\n" + host + "Connection: Upgrade\r\nUpgrade: websocket\r\n" + chunked,
			unsupportedUpgrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(recorder.snapshot())
			status, body := sendRaw(t, g, tc.raw)
			if status != http.StatusForbidden || body != "unsupported inspected request: "+tc.reason+"\n" || len(seen()) != 0 {
				t.Fatalf("status=%d body=%q", status, body)
			}
			events := recorder.snapshot()[before:]
			if len(events) != 1 || events[0].Allowed || events[0].Outcome != audit.RefusedRequest ||
				events[0].RunUID != testIdentity().Execution.UID ||
				!strings.HasSuffix(events[0].DenyReason, tc.reason) || events[0].Operation == "" {
				t.Fatalf("recorded %+v", events)
			}
		})
	}
}
