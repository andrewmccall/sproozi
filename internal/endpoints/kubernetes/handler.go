package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

const Authority = "kubernetes.default.svc:443"

// watchMargin is how long past its timeoutSeconds the gateway keeps a watch open.
const watchMargin = 5 * time.Second

// HandlerConfig controls the trusted upstream and bounded response handling.
type HandlerConfig struct {
	Upstream         *url.URL
	Client           *http.Client
	MaxResponseBytes int64
	MaxWatchSeconds  int
	AuditLogger      audit.Writer
}

type Handler struct {
	Config HandlerConfig
	mcp    http.Handler
}

// NewHandler constructs a Kubernetes semantic capability handler.
func NewHandler(config HandlerConfig) *Handler {
	h := &Handler{Config: config}
	h.mcp = h.newMCPHandler()
	return h
}

// ServeHTTP exposes the handler to the shared gateway.
// It deliberately requires identity in context; Kubernetes never has a
// destination-specific bearer-token authentication path.
func (h *Handler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	identity, ok := gateway.IdentityFromContext(req.Context())
	if !ok {
		http.Error(w, "gateway identity required", http.StatusUnauthorized)
		return
	}
	if req.URL.Path == "/mcp" && h.mcp != nil {
		h.serveMCP(w, req)
		return
	}
	response, err := h.authorizeAndForward(req.Context(), identity, req)
	if err != nil {
		message := "kubernetes request denied"
		var bound *requestError
		if errors.As(err, &bound) {
			message += ": " + bound.reason
		}
		// authorizeAndForward recorded the request; a budget the gateway
		// could not account is answered 503 budget_unavailable (ADR 0082).
		refusal := gateway.UpstreamRefusal(sprooziv1alpha1.CapabilityKubernetesRead, err,
			gateway.Refusal{Status: http.StatusForbidden, Message: message})
		http.Error(w, refusal.Text(), refusal.Status)
		return
	}
	defer func() { _ = response.Body.Close() }()
	for key, values := range response.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(flushingWriter{w}, response.Body)
}

func (h *Handler) authorizeAndForward(ctx context.Context, identity *gateway.ExecutionGrant, req *http.Request) (response *http.Response, requestErr error) {
	event := gateway.AuditEvent(ctx, "kubernetes.read")
	event.Service = "kubernetes"
	defer func() {
		if h.Config.AuditLogger == nil {
			return
		}
		if requestErr != nil && event.DenyReason == "" {
			// Arbitrary upstream errors can contain URLs or data.
			event.DenyReason = "kubernetes request denied or failed"
		} else if requestErr == nil && response != nil {
			event.Allowed, event.Outcome = true, audit.Served
			event.UpstreamStatus = response.StatusCode
		}
		if requestErr != nil && event.Outcome == "" {
			event.Outcome = audit.UpstreamFailed
		}
		gateway.Record(ctx, h.Config.AuditLogger, event)
	}()
	op, err := ParseOperation(req)
	if err != nil {
		event.Outcome = audit.RefusedRequest
		return nil, err
	}
	event.Operation = "kubernetes." + op.Verb
	event.Resource = req.URL.Path
	if !allowed(identity, op) {
		event.DenyReason, event.Outcome = "operation not permitted by policy", audit.RefusedPolicy
		return nil, fmt.Errorf("kubernetes: operation denied")
	}
	// Both compositions set the upstream and its client; without either the
	// route is not configured.
	if h.Config.Upstream == nil || h.Config.Client == nil {
		event.Outcome = audit.Unavailable
		return nil, fmt.Errorf("kubernetes: upstream is not configured")
	}
	base := *h.Config.Upstream
	base.Path = strings.TrimRight(base.Path, "/") + req.URL.Path
	base.RawQuery = req.URL.RawQuery
	// A read sends no body, whatever the workload sent with it.
	forward, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		event.Outcome = audit.Unavailable
		return nil, fmt.Errorf("kubernetes: build request: %w", err)
	}
	for k, values := range req.Header {
		for _, value := range values {
			if !strings.EqualFold(k, "Authorization") && !strings.EqualFold(k, "Proxy-Authorization") && !strings.HasPrefix(strings.ToLower(k), "impersonate-") {
				forward.Header.Add(k, value)
			}
		}
	}
	// Kubernetes authentication belongs exclusively to the gateway's own
	// in-cluster rest.Config transport. Never derive or forward a workload
	// credential from the authenticated run identity.
	client := h.Config.Client
	// Copy the caller-owned client: every composition must refuse redirects,
	// including transports that inject credentials on each request.
	upstreamClient := *client
	upstreamClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	callCtx := forward.Context()
	cancel := func() {}
	if op.Watch {
		max := h.Config.MaxWatchSeconds
		if max == 0 {
			max = 300
		}
		if v := req.URL.Query().Get("timeoutSeconds"); v != "" {
			n, _ := strconv.Atoi(v)
			if n < max {
				max = n
			}
		}
		// Kubernetes ends the watch itself at timeoutSeconds; the margin lets
		// it close the stream cleanly before the gateway's deadline cuts it.
		// The request context carries the inspected connection's deadline,
		// so a watch opened late on a connection ends with that instead.
		callCtx, cancel = context.WithTimeout(callCtx, time.Duration(max)*time.Second+watchMargin)
		// The body owns cancellation after headers have been returned.
		forward = forward.WithContext(callCtx)
		// A client Timeout covers reading the body, so it would end a watch
		// early; the deadline above bounds the watch instead.
		upstreamClient.Timeout = 0
	}
	if err := gateway.Spend(ctx); err != nil {
		event.Outcome = gateway.SpendOutcome(err)
		cancel()
		return nil, err
	}
	resp, err := upstreamClient.Do(forward)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &responseBody{ReadCloser: resp.Body, cancel: cancel}
	if h.Config.MaxResponseBytes > 0 && resp.Body != nil {
		resp.Body = &boundedBody{ReadCloser: resp.Body, remaining: h.Config.MaxResponseBytes}
	}
	return resp, nil
}

type boundedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, fmt.Errorf("kubernetes: response exceeds limit")
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func allowed(id *gateway.ExecutionGrant, op Operation) bool {
	if op.Discovery {
		return (op.APIGroup == "" || op.APIGroup == appsAPIGroup) && (op.Version == "" || op.Version == "v1")
	}
	if !supportedResource(op) {
		return false
	}
	if op.Namespace == "" || !containsString(id.Policy.Spec.KubernetesRead.Namespaces, op.Namespace) {
		return false
	}
	resource := sprooziv1alpha1.KubernetesReadResource(op.Resource)
	if op.Subresource != "" {
		resource = sprooziv1alpha1.KubernetesReadResource(op.Resource + "/" + op.Subresource)
	}
	return slices.Contains(id.Policy.Spec.KubernetesRead.Resources, resource)
}
func containsString(xs []string, x string) bool {
	return slices.Contains(xs, x)
}

// Closing or exhausting a response releases its watch deadline.
type responseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *responseBody) Close() error { b.cancel(); return b.ReadCloser.Close() }
func (b *responseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.cancel()
	}
	return n, err
}

type flushingWriter struct{ http.ResponseWriter }

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// Resource names are meaningful only within their supported group and version.
func supportedResource(op Operation) bool {
	if op.Version != "v1" {
		return false
	}
	switch op.Resource {
	case "pods":
		return op.APIGroup == "" && (op.Subresource == "" || op.Subresource == "log")
	case "events", "services":
		return op.APIGroup == "" && op.Subresource == ""
	case "deployments", "replicasets", "statefulsets":
		return op.APIGroup == appsAPIGroup && op.Subresource == ""
	default:
		return false
	}
}
