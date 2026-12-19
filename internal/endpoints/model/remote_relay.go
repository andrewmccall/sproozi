package model

import (
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455 fixes SHA-1 for its handshake, which proves nothing secret.
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// codexRemotePath is where stock Codex 0.178.0 reaches its remote control on
// chatgpt.com.
const codexRemotePath = "/backend-api/wham/remote/control/server"

// codexRemoteRelay is the WebSocket that carries everything between Codex and
// a paired phone.
const codexRemoteRelay = codexRemotePath

// codexRemoteRoutes are the other requests Codex was recorded making for
// remote control: it enrols or refreshes its host, and makes and follows a
// pairing code.
var codexRemoteRoutes = []RemoteRoute{
	{Path: regexp.MustCompile(`^` + codexRemotePath + `/(enroll|refresh|pair|pair/status)$`), Methods: []string{http.MethodPost}},
}

// maxRelayBytes bounds what one relay connection carries each way. The gateway
// copies it through a fixed buffer and never holds it; a harness that reaches
// the bound connects again.
const maxRelayBytes = 256 << 20

// websocketGUID is RFC 6455's constant for the handshake.
const websocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	websocketKey     = "Sec-Websocket-Key"
	websocketVersion = "Sec-Websocket-Version"
	websocketAccept  = "Sec-Websocket-Accept"
	websocketName    = "websocket"
)

// serveRelay serves the vendor's WebSocket to a visit a person switched remote
// control on for. Nothing is dialled before that check, only the vendor's
// fixed address is, and the harness is answered 101 only after the vendor
// was. What the two then exchange is opaque to the gateway: it bounds how
// long, how much and to whom, and cuts both sides once remote control is
// switched off (ADR 0098).
func (h *RemoteControl) serveRelay(w http.ResponseWriter, r *http.Request) {
	e := gateway.AuditEvent(r.Context(), r.Method+" "+r.URL.Path)
	e.Service = "remote-control"
	grant, identified := gateway.IdentityFromContext(r.Context())
	if h.RelayPath == "" || r.URL.Path != h.RelayPath || r.URL.RawPath != "" || r.URL.RawQuery != "" || !identified ||
		h.Access(r.Context(), grant) != RemoteOn {
		h.refuse(w, r, e, http.StatusForbidden, "remote control is not switched on for this session")
		return
	}
	key := r.Header.Values(websocketKey)
	if len(key) != 1 || !validWebsocketKey(key[0]) || r.Header.Get(websocketVersion) != "13" {
		h.refuse(w, r, e, http.StatusBadRequest, "an invalid WebSocket request")
		return
	}
	// The relay may last as long as a model call; the harness then reconnects.
	extended, end := proxytransport.ExtendModelCall(r.Context(), 0)
	defer end()
	ctx, stop := context.WithCancel(h.whileOn(extended, grant))
	defer stop()
	resp, err := h.dialRelay(ctx, r)
	if err != nil {
		status, reason := http.StatusBadGateway, "the remote control connection failed"
		if errors.Is(err, gateway.ErrCredentialLeak) {
			status, reason = http.StatusForbidden, gateway.ErrCredentialLeak.Error()
		}
		h.refuse(w, r, e, status, reason)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	e.UpstreamStatus = resp.StatusCode
	if resp.StatusCode >= http.StatusBadRequest {
		// The harness reads the vendor's status and its reason to decide
		// whether to enrol again or wait.
		e.Allowed, e.Outcome = true, audit.Served
		h.record(r, e)
		copyAnswer(w, resp, maxRemoteAnswer)
		return
	}
	upstream, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok || !strings.EqualFold(resp.Header.Get("Upgrade"), websocketName) ||
		resp.Header.Get(websocketAccept) != acceptFor(key[0]) {
		h.refuse(w, r, e, http.StatusBadGateway, "an invalid WebSocket answer from the vendor")
		return
	}
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		h.refuse(w, r, e, http.StatusInternalServerError, "the connection can't carry a WebSocket")
		return
	}
	defer func() { _ = client.Close() }()
	// The stop closes both, so neither copy outlives the switch, the visit or
	// the lifetime, whatever it waits for.
	cut := context.AfterFunc(ctx, func() { _, _ = client.Close(), upstream.Close() })
	defer cut()
	if buffered.Reader.Buffered() != 0 {
		// Nothing may follow the request before its answer.
		e.DenyReason, e.Outcome = "bytes sent before the WebSocket was open", audit.RefusedRequest
		h.record(r, e)
		return
	}
	e.Allowed, e.Outcome = true, audit.Served
	h.record(r, e)
	var answer strings.Builder
	fmt.Fprintf(&answer, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n%s: %s\r\n",
		websocketName, websocketAccept, acceptFor(key[0]))
	for _, name := range []string{"Sec-Websocket-Protocol", "Sec-Websocket-Extensions"} {
		if value := resp.Header.Get(name); value != "" {
			answer.WriteString(name + ": " + value + "\r\n")
		}
	}
	if _, err = io.WriteString(client, answer.String()+"\r\n"); err != nil {
		return
	}
	var copies sync.WaitGroup
	for _, way := range [][2]io.ReadWriteCloser{{client, upstream}, {upstream, client}} {
		copies.Go(func() {
			// Whichever side ends first ends the other.
			defer stop()
			_, _ = io.Copy(way[0], io.LimitReader(way[1], maxRelayBytes))
		})
	}
	copies.Wait()
}

// dialRelay sends the harness's WebSocket request to the vendor with the
// harness's own credential. The transport removed every header of the
// harness's connection to the gateway.
func (h *RemoteControl) dialRelay(ctx context.Context, r *http.Request) (*http.Response, error) {
	upstream, err := http.NewRequestWithContext(ctx, http.MethodGet, h.UpstreamURL+h.RelayPath, http.NoBody)
	if err != nil {
		return nil, err
	}
	copyRelayedHeaders(upstream.Header, r.Header)
	upstream.Header.Set("Connection", "Upgrade")
	upstream.Header.Set("Upgrade", websocketName)
	client := *h.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(upstream)
}

func (h *RemoteControl) record(r *http.Request, e audit.Event) {
	if h.AuditLogger != nil {
		gateway.Record(r.Context(), h.AuditLogger, e)
	}
}

// maxRemoteAnswer bounds the answer to a WebSocket the vendor refused.
const maxRemoteAnswer = 64 << 10

// copyAnswer passes on a vendor's refusal of a WebSocket.
func copyAnswer(w http.ResponseWriter, resp *http.Response, limit int64) {
	for _, name := range []string{contentTypeHeader, "Retry-After"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, limit))
}

func validWebsocketKey(key string) bool {
	raw, err := base64.StdEncoding.DecodeString(key)
	return err == nil && len(raw) == 16
}

func acceptFor(key string) string {
	sum := sha1.Sum([]byte(key + websocketGUID)) //nolint:gosec // see the import.
	return base64.StdEncoding.EncodeToString(sum[:])
}
