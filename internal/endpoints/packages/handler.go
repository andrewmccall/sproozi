// Package packagesgateway enforces the packages.install semantic capability.
package packages

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	packagepolicy "github.com/andrewmccall/sproozi/internal/packages"
)

const (
	pythonFilesHost = "files.pythonhosted.org"
	pythonIndexHost = "pypi.org"
	// The handler serves the PyPI index and the file host it links to.
	IndexAuthority = pythonIndexHost + ":443"
	FilesAuthority = pythonFilesHost + ":443"
)

type HandlerConfig struct {
	AuditLogger audit.Writer
	HTTPClient  *http.Client
}
type Handler struct{ Config HandlerConfig }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, ok := gateway.IdentityFromContext(r.Context())
	if !ok {
		http.Error(w, "gateway identity required", http.StatusUnauthorized)
		return
	}
	e := gateway.AuditEvent(r.Context(), "packages.install")
	e.Service = "pypi"
	h.handlePackage(w, r, e, id)
}
func (h *Handler) handlePackage(w http.ResponseWriter, r *http.Request, e audit.Event, identity *gateway.ExecutionGrant) {
	decision := packagepolicy.AuthorizePath(identity.Policy.Spec.PackagesInstall, packagepolicy.Request{Method: r.Method, Host: r.URL.Hostname(), Path: r.URL.Path})
	if !decision.Allowed {
		h.deny(r.Context(), w, e, http.StatusForbidden, "package request denied: "+decision.Reason)
		return
	}
	if h.Config.HTTPClient == nil {
		h.deny(r.Context(), w, e, http.StatusServiceUnavailable, "package gateway unavailable")
		return
	}
	upstreamURL, err := packageUpstreamURL("https://pypi.org", r.URL.Hostname(), r.URL.Path)
	if err != nil || r.URL.RawQuery != "" {
		e.Outcome = audit.RefusedRequest
		h.deny(r.Context(), w, e, http.StatusForbidden, "package URL is not canonical")
		return
	}
	upstreamReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, nil)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusInternalServerError, "failed to build package request")
		return
	}
	if decision.Artifact == nil {
		// The index also comes as JSON (PEP 691); LockedIndexPage reads HTML.
		upstreamReq.Header.Set("Accept", "text/html")
	}
	// Never let the generic client follow a registry redirect. Each redirect
	// target must be parsed and authorized against the package lock before a new
	// request is made; this handler intentionally has no such implicit path.
	packageClient := *h.Config.HTTPClient
	packageClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if err := gateway.Spend(r.Context()); err != nil {
		gateway.RefuseText(r.Context(), w, h.Config.AuditLogger, e, gateway.BudgetRefusal(api.CapabilityPackagesInstall, err,
			gateway.Refusal{Status: http.StatusTooManyRequests, Message: err.Error()}))
		return
	}
	resp, err := packageClient.Do(upstreamReq)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusBadGateway, "package upstream request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		e.Outcome = audit.RefusedPolicy
		h.deny(r.Context(), w, e, http.StatusBadGateway, "package redirect requires explicit revalidation")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		h.copyResponse(w, resp, nil)
		h.auditAllowed(r.Context(), e, resp.StatusCode)
		return
	}
	if decision.Artifact != nil {
		body, verifyErr := packagepolicy.VerifyArtifact(identity.Policy.Spec.PackagesInstall, decision.Artifact, resp.Body)
		if verifyErr != nil {
			e.Outcome = audit.RefusedPolicy
			h.deny(r.Context(), w, e, http.StatusBadGateway, "package artifact verification failed")
			return
		}
		h.copyResponse(w, resp, body)
		h.auditAllowed(r.Context(), e, resp.StatusCode)
		return
	}
	// The registry's page lists every file of the project. The sandbox gets a
	// page built here instead, with only the locked wheels on it. pip requests
	// each wheel separately, where VerifyArtifact checks its bytes.
	page, err := packagepolicy.LockedIndexPage(identity.Policy.Spec.PackagesInstall, resp.Body)
	switch {
	case errors.Is(err, packagepolicy.ErrNoLockedFile):
		// 404, which clients do not retry: the registry has nothing to serve.
		e.Outcome = audit.UpstreamFailed
		h.deny(r.Context(), w, e, http.StatusNotFound, "package index lists no locked file")
		return
	case errors.Is(err, packagepolicy.ErrIndexUnread):
		h.deny(r.Context(), w, e, http.StatusBadGateway, "package upstream response failed")
		return
	case err != nil:
		e.Outcome = audit.RefusedPolicy
		h.deny(r.Context(), w, e, http.StatusBadGateway, "package index refused: "+err.Error())
		return
	}
	// The registry's headers (its ETag, encoding and cache lifetime) describe
	// the registry's page, so none is relayed.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(page)))
	_, _ = w.Write(page)
	h.auditAllowed(r.Context(), e, resp.StatusCode)
}

// packageUpstreamURL preserves the registry host selected by the client. A
// PyPI simple response commonly points at files.pythonhosted.org, so routing
// every request through PackageBaseURL (normally pypi.org) silently changes
// the destination identity and can make the package lock meaningless.
// PackageBaseURL supplies only the administrator-owned scheme and deployment
// endpoint; the host is always taken from the already-authorized request.
func packageUpstreamURL(base, requestHost, path string) (string, error) {
	baseURL, err := url.Parse(base)
	if err != nil || baseURL.Scheme != "https" || baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return "", fmt.Errorf("package base URL is not canonical")
	}
	if requestHost != pythonIndexHost && requestHost != pythonFilesHost {
		return "", fmt.Errorf("package host is not approved")
	}
	baseURL.Host = requestHost
	baseURL.Path = ""
	return url.JoinPath(baseURL.String(), path)
}

// copyResponse relays the registry's status and headers with body, the bytes
// the gateway verified, or none for a status it relays without its body. The
// registry's Content-Length describes the registry's body, so the length sent
// is body's own.
func (h *Handler) copyResponse(w http.ResponseWriter, response *http.Response, body []byte) {
	for k, vv := range response.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(body)
}
func (h *Handler) auditAllowed(ctx context.Context, e audit.Event, status int) {
	e.Allowed, e.Outcome = true, audit.Served
	e.UpstreamStatus = status
	gateway.Record(ctx, h.Config.AuditLogger, e)
}

// deny writes a plain-text HTTP error and logs a denied audit event.
func (h *Handler) deny(ctx context.Context, w http.ResponseWriter, e audit.Event, status int, reason string) {
	e.Allowed = false
	e.DenyReason = reason
	if e.Outcome == "" {
		e.Outcome = gateway.RefusalOutcome(status)
	}
	gateway.Record(ctx, h.Config.AuditLogger, e)
	http.Error(w, reason, status)
}
