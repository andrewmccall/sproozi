package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	// AnthropicSignInAuthority serves Claude Code's OAuth sign-in and refresh.
	AnthropicSignInAuthority = "platform.claude.com:443"
	// OpenAISignInAuthority serves Codex's ChatGPT device-code sign-in and refresh.
	OpenAISignInAuthority = "auth.openai.com:443"
	maxRelayRequestBytes  = 64 << 10
	maxRelayResponseBytes = 8 << 20
	// maxProjectedBytes bounds a response the gateway projects.
	maxProjectedBytes = 64 << 10
)

// RelayRoute is one request a Relay passes on: an exact method, an exact
// path or clean path prefix, and whether a query string is allowed.
type RelayRoute struct {
	Method, Path string
	Query        bool
	Prefix       bool
	// Project, when set, replaces a successful response's body with what it
	// returns, and a refusal's with nothing, so no provider text reaches the
	// workload unread. A body it cannot read is refused.
	Project func(body []byte) ([]byte, error)
}

// Relay passes a harness's own sign-in, token refresh and account metadata
// requests to its provider unchanged (ADR 0047), except a response a route
// projects (ADR 0086). It charges no budget and never records a body, because
// both directions carry tokens. Every other request is refused.
type Relay struct {
	UpstreamURL string
	Routes      []RelayRoute
	HTTPClient  *http.Client
	AuditLogger audit.Writer
	Service     string
	// Auth attaches a gateway-held credential; nil or workload mode forwards
	// the harness's own.
	Auth modelauth.Authenticator
}

// NewAnthropicSignInHandler relays Anthropic's sign-in routes to upstreamURL,
// such as a fixture.
func NewAnthropicSignInHandler(upstreamURL string, client *http.Client, logger audit.Writer) *Relay {
	anthropic, _ := ProviderFor(ProviderAnthropic)
	relay := anthropic.SignInRelay(client, logger)
	relay.UpstreamURL = upstreamURL
	return relay
}

func (h *Relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e := gateway.AuditEvent(r.Context(), r.URL.Path)
	e.Service = h.Service
	matched := slices.IndexFunc(h.Routes, func(route RelayRoute) bool {
		matches := route.Path == r.URL.Path
		if route.Prefix {
			matches = r.URL.Path == path.Clean(r.URL.Path) && strings.HasPrefix(r.URL.Path, route.Path)
		}
		return route.Method == r.Method && matches && (route.Query || r.URL.RawQuery == "")
	})
	if matched < 0 {
		// Record the request shape, never query names or values, which can
		// contain credentials. An unrecognized method can carry one too.
		method := "unrecognized"
		if slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
			http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace, http.MethodPatch}, r.Method) {
			method = r.Method
		}
		// A path the relay serves, with the wrong method or a query, is a
		// malformed request; any other path is not relayed by decision.
		e.Outcome = audit.RefusedPolicy
		if slices.ContainsFunc(h.Routes, func(route RelayRoute) bool {
			return route.Path == r.URL.Path || route.Prefix && strings.HasPrefix(r.URL.Path, route.Path)
		}) {
			e.Outcome = audit.RefusedRequest
		}
		h.refuse(r.Context(), w, e, http.StatusForbidden, fmt.Sprintf(
			"the gateway relays only the provider's sign-in and account requests (method %s; query parameters present: %t)",
			method, r.URL.RawQuery != ""))
		return
	}
	body, err := readBounded(r.Body, maxRelayRequestBytes)
	if errors.Is(err, gateway.ErrCredentialLeak) {
		h.refuse(r.Context(), w, e, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		h.refuse(r.Context(), w, e, http.StatusRequestEntityTooLarge, "relayed request exceeds gateway limit")
		return
	}
	if r.Method == http.MethodGet {
		// An account read sends no body, whatever the workload sent.
		body = nil
	}
	upstream, err := http.NewRequestWithContext(r.Context(), r.Method, h.UpstreamURL+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		h.refuse(r.Context(), w, e, http.StatusInternalServerError, "failed to build relayed request")
		return
	}
	copyRelayedHeaders(upstream.Header, r.Header)
	if h.Auth != nil && h.Auth.Mode() != modelauth.WorkloadMode {
		if err = h.Auth.Authorize(upstream); err != nil {
			h.refuse(r.Context(), w, e, http.StatusServiceUnavailable, "provider authentication is unavailable")
			return
		}
	}
	client := *h.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(upstream)
	if err != nil {
		h.refuse(r.Context(), w, e, http.StatusBadGateway, "relayed request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := readBounded(resp.Body, maxRelayResponseBytes)
	if err != nil {
		h.refuse(r.Context(), w, e, http.StatusBadGateway, "relayed response exceeds gateway limit")
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if project := h.Routes[matched].Project; project != nil {
		var projected []byte
		if resp.StatusCode/100 == 2 {
			if len(reply) > maxProjectedBytes {
				err = errors.New("over the projection limit")
			} else {
				projected, err = project(reply)
			}
		}
		if err != nil {
			h.refuse(r.Context(), w, e, http.StatusBadGateway, "the gateway could not read the provider's account response")
			return
		}
		contentType, reply = jsonMediaType, projected
	}
	e.Allowed, e.Outcome, e.UpstreamStatus = true, audit.Served, resp.StatusCode
	h.log(r.Context(), e)
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(reply)
}

func (h *Relay) refuse(ctx context.Context, w http.ResponseWriter, e audit.Event, status int, reason string) {
	e.DenyReason = reason
	if e.Outcome == "" {
		e.Outcome = gateway.RefusalOutcome(status)
	}
	h.log(ctx, e)
	http.Error(w, reason, status)
}

func (h *Relay) log(ctx context.Context, e audit.Event) {
	if h.AuditLogger != nil {
		gateway.Record(ctx, h.AuditLogger, e)
	}
}

// copyRelayedHeaders copies a workload's request headers except cookies, the
// gateway credential and those that belong to its own connection.
func copyRelayedHeaders(target, source http.Header) {
	for name, values := range source {
		switch strings.ToLower(name) {
		case "cookie", "proxy-authorization", "accept-encoding", "connection", "content-length":
			continue
		}
		target[name] = values
	}
}
