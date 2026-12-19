package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// maxRemoteBytes bounds one remote-control upload; a harness sends the
// conversation in batches.
const maxRemoteBytes = 8 << 20

// remoteRecheck is how often an open event stream is checked against the
// visit's switch. A stop waits longer than this after switching remote
// control off before it takes a turn as the last (cmd/native-session
// inputSettle and turnlessSettle), so no later prompt arrives.
const remoteRecheck = time.Second

// RemoteRoute is one request a harness's remote control makes: an exact path
// and its methods.
type RemoteRoute struct {
	Path    *regexp.Regexp
	Methods []string
	// Stream marks a request whose answer stays open to carry prompts. It
	// takes a query string, which no other request may have.
	Stream bool
	// Start marks an account read the harness makes as it starts, to learn
	// whether the account has remote control. It is served to every visit
	// that can have it switched on, before anyone does.
	Start bool
	// Narrow, if set, returns the headers and body to send for a request of
	// the session with this remote name, or refuses it. Without it the
	// harness's own are sent.
	Narrow func(remoteName string, header http.Header, body io.Reader) (http.Header, []byte, error)
	// PerVisit, if set, is how many of these requests a vendor may accept
	// from one visit. Each gateway process counts its own.
	PerVisit int
}

// RemoteAccess is what the gateway serves an execution of its harness's
// remote control: nothing, the reads at its start, or all of it.
type RemoteAccess int

const (
	// RemoteNone: the visit can't have remote control switched on.
	RemoteNone RemoteAccess = iota
	// RemoteOffered: it can, and nobody has.
	RemoteOffered
	// RemoteOn: a person switched it on.
	RemoteOn
)

const claudeRemoteSession = `(cse|session)_[A-Za-z0-9]{1,64}`

// claudeRemoteRoutes are the requests stock Claude Code 2.1.348 was recorded
// making on api.anthropic.com for remote control, with the two account reads
// it makes first.
var claudeRemoteRoutes = []RemoteRoute{
	{Path: regexp.MustCompile(`^/api/oauth/(profile|claude_cli/roles)$`), Methods: []string{http.MethodGet}, Start: true},
	{Path: regexp.MustCompile(`^/v1/code/sessions$`), Methods: []string{http.MethodPost}},
	// Read before reconnecting to an earlier remote session.
	{Path: regexp.MustCompile(`^/v1/code/sessions/` + claudeRemoteSession + `$`), Methods: []string{http.MethodGet}},
	{Path: regexp.MustCompile(`^/v1/code/sessions/` + claudeRemoteSession + `/(bridge|client/presence)$`),
		Methods: []string{http.MethodPost}},
	{Path: regexp.MustCompile(`^/v1/code/sessions/` + claudeRemoteSession + `/worker$`),
		Methods: []string{http.MethodGet, http.MethodPut}},
	{Path: regexp.MustCompile(`^/v1/code/sessions/` + claudeRemoteSession + `/worker/events/stream$`),
		Methods: []string{http.MethodGet}, Stream: true},
	{Path: regexp.MustCompile(`^/v1/code/sessions/` + claudeRemoteSession + `/worker/(events|events/delivery|heartbeat)$`),
		Methods: []string{http.MethodPost}},
	{Path: regexp.MustCompile(`^/v1/sessions/` + claudeRemoteSession + `/archive$`), Methods: []string{http.MethodPost}},
}

// RemoteControl serves a vendor's remote-control requests beside its model
// API, only to a visit a person switched remote control on for, and forwards
// only the credential the harness sends: its own sign-in, or the token the
// vendor issued it for the remote session. Every other request, and every
// other visit's, reaches Next, which refuses what it does not serve. It
// charges no budget and records a request's method, path and status, never its
// query, headers or body (ADR 0098).
type RemoteControl struct {
	Next   http.Handler
	Access func(context.Context, *gateway.ExecutionGrant) RemoteAccess
	Routes []RemoteRoute
	// RelayPath is the one path where the vendor's WebSocket is served, if
	// the harness opens one (remote_relay.go).
	RelayPath   string
	UpstreamURL string
	HTTPClient  *http.Client
	AuditLogger audit.Writer
	// accepted counts the PerVisit requests by execution UID.
	mu       sync.Mutex
	accepted map[string]int
}

// count adds n to the visit's accepted requests and reports whether they stay
// within limit. It adds nothing if not.
func (h *RemoteControl) count(visit string, n, limit int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accepted[visit]+n > limit {
		return false
	}
	if h.accepted == nil {
		h.accepted = map[string]int{}
	}
	h.accepted[visit] += n
	return true
}

// route is the route that serves r, if any.
func (h *RemoteControl) route(r *http.Request) (RemoteRoute, bool) {
	// An unusually encoded path could read differently upstream.
	if r.URL.RawPath != "" {
		return RemoteRoute{}, false
	}
	i := slices.IndexFunc(h.Routes, func(route RemoteRoute) bool {
		return route.Path.MatchString(r.URL.Path) && slices.Contains(route.Methods, r.Method) &&
			(route.Stream || r.URL.RawQuery == "" && !r.URL.ForceQuery)
	})
	if i < 0 {
		return RemoteRoute{}, false
	}
	return h.Routes[i], true
}

func (h *RemoteControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if proxytransport.Upgrading(r.Context()) {
		h.serveRelay(w, r)
		return
	}
	route, ok := h.route(r)
	grant, identified := gateway.IdentityFromContext(r.Context())
	needs := RemoteOn
	if route.Start {
		needs = RemoteOffered
	}
	if !ok || !identified || h.Access(r.Context(), grant) < needs {
		h.Next.ServeHTTP(w, r)
		return
	}
	e := gateway.AuditEvent(r.Context(), r.Method+" "+r.URL.Path)
	e.Service = "remote-control"
	target := h.UpstreamURL + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	body := io.ReadCloser(http.NoBody)
	if r.ContentLength != 0 {
		body = http.MaxBytesReader(w, r.Body, maxRemoteBytes)
	}
	header, length := http.Header{}, r.ContentLength
	if route.Narrow != nil {
		narrowed, data, err := route.Narrow(grant.RemoteName, r.Header, body)
		if err != nil {
			h.refuse(w, r, e, http.StatusBadRequest, err.Error())
			return
		}
		header, body, length = narrowed, io.NopCloser(bytes.NewReader(data)), int64(len(data))
	} else {
		copyRelayedHeaders(header, r.Header)
	}
	ctx := r.Context()
	if route.Stream {
		// Claude Code gives up after its connection dropped more than 72
		// times in 24 hours, so the stream may last as long as a model call.
		extended, end := proxytransport.ExtendModelCall(ctx, 0)
		defer end()
		ctx = h.whileOn(extended, grant)
	}
	upstream, err := http.NewRequestWithContext(ctx, r.Method, target, body)
	if err != nil {
		h.refuse(w, r, e, http.StatusInternalServerError, "failed to build the remote control request")
		return
	}
	upstream.ContentLength, upstream.Header = length, header
	if route.PerVisit != 0 && !h.count(grant.Execution.UID, 1, route.PerVisit) {
		h.refuse(w, r, e, http.StatusTooManyRequests, "too many of these remote control requests in this session")
		return
	}
	client := *h.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(upstream)
	if route.PerVisit != 0 && (err != nil || resp.StatusCode >= http.StatusMultipleChoices) {
		h.count(grant.Execution.UID, -1, route.PerVisit)
	}
	if err != nil {
		if errors.Is(err, gateway.ErrCredentialLeak) {
			h.refuse(w, r, e, http.StatusForbidden, gateway.ErrCredentialLeak.Error())
			return
		}
		h.refuse(w, r, e, http.StatusBadGateway, "the remote control request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	// Recorded when the answer starts: the event stream lasts as long as its
	// connection.
	e.Allowed, e.Outcome, e.UpstreamStatus = true, audit.Served, resp.StatusCode
	if h.AuditLogger != nil {
		gateway.Record(r.Context(), h.AuditLogger, e)
	}
	if contentType := resp.Header.Get(contentTypeHeader); contentType != "" {
		w.Header().Set(contentTypeHeader, contentType)
	}
	if after := resp.Header.Get("Retry-After"); after != "" {
		w.Header().Set("Retry-After", after)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	control := http.NewResponseController(w)
	// The harness waits for the stream's status before its first event.
	_ = control.Flush()
	_, _ = io.Copy(flushingWriter{w, control}, resp.Body)
}

// whileOn ends ctx soon after remote control is switched off for grant.
func (h *RemoteControl) whileOn(ctx context.Context, grant *gateway.ExecutionGrant) context.Context {
	on, off := context.WithCancel(ctx)
	go func() {
		defer off()
		ticker := time.NewTicker(remoteRecheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if h.Access(ctx, grant) != RemoteOn {
					return
				}
			}
		}
	}()
	return on
}

func (h *RemoteControl) refuse(w http.ResponseWriter, r *http.Request, e audit.Event, status int, reason string) {
	e.DenyReason, e.Outcome = reason, gateway.RefusalOutcome(status)
	if h.AuditLogger != nil {
		gateway.Record(r.Context(), h.AuditLogger, e)
	}
	gateway.Refusal{Status: status, Type: "permission_error", Code: "remote_control_refused", Message: reason}.WriteJSON(w)
}

// flushingWriter sends each piece of an event stream as it arrives.
type flushingWriter struct {
	io.Writer
	control *http.ResponseController
}

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil {
		_ = w.control.Flush()
	}
	return n, err
}
