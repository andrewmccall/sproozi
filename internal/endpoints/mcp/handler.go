package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/boundedio"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/mcppolicy"
)

const maxResponseBytes = 8 << 20
const discoverMethod = "server/discover"
const toolsCallMethod = "tools/call"
const cancelledMethod = "notifications/cancelled"

// toolsCallOperation is the audit operation of a named MCP tool call.
const toolsCallOperation = "mcp.tools.call"

type HandlerConfig struct {
	Registry    *Registry
	HTTPClient  *http.Client
	Budgets     *budget.Tracker
	AuditLogger audit.Writer
}

type Handler struct {
	config    HandlerConfig
	transport http.RoundTripper
}

// NewHandler returns the handler for named MCP servers. Its upstream
// transport is config.HTTPClient's or, without one, the upstream package's
// standard transport, which uses the gateway's proxy variables like every
// other outgoing client (ADR 0075).
func NewHandler(config HandlerConfig) *Handler {
	var transport http.RoundTripper
	if config.HTTPClient != nil && config.HTTPClient.Transport != nil {
		transport = config.HTTPClient.Transport
	} else {
		transport = upstream.NewTransport(upstream.TransportOptions{})
	}
	return &Handler{config: config, transport: transport}
}

// ServeHTTP exposes only policy-approved tool calls. Upstream session IDs,
// cookies, credentials and server-initiated authority never reach the workload.
//
// A tool call that finds the budget unavailable answers 503
// budget_unavailable in place of the protocol's reply (ADR 0082).
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gateway.ServeRefusable(w, r, http.HandlerFunc(h.serve))
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	identity, ok := gateway.IdentityFromContext(r.Context())
	if !ok {
		http.Error(w, "gateway identity required", http.StatusUnauthorized)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/mcp/")
	capability := api.CapabilityKind("mcp." + name)
	event := gateway.AuditEvent(r.Context(), "mcp.request")
	event.Capability, event.Service = string(capability), "mcp"
	if _, valid := capability.MCPServerName(); !valid || r.URL.Path != "/mcp/"+name ||
		r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("Origin")) != 0 {
		// Do not audit unvalidated path data, which might contain a secret.
		event.Capability = ""
		event.Outcome = audit.RefusedRequest
		h.deny(r.Context(), w, event, http.StatusForbidden, "unsupported MCP request")
		return
	}
	registration, registered := h.config.Registry.servers[name]
	if !registered {
		event.Capability = ""
		h.deny(r.Context(), w, event, http.StatusForbidden, fmt.Sprintf("MCP server %q is not registered in the gateway's MCP "+
			"registry; add it to servers.json and restart the gateway", name))
		return
	}
	if !identity.Permits(capability) {
		h.deny(r.Context(), w, event, http.StatusForbidden, "MCP capability denied")
		return
	}
	if r.Method != http.MethodPost {
		h.deny(r.Context(), w, event, http.StatusMethodNotAllowed, "MCP POST required")
		return
	}
	rules, err := mcppolicy.CompileScope(identity.Policy.Spec.MCPServers[name])
	if err != nil {
		h.deny(r.Context(), w, event, http.StatusForbidden, fmt.Sprintf("MCP tool scope mcpServers.%s is invalid: %v", name, err))
		return
	}
	// Parse the bounded envelope once for ambiguity checks; the SDK still owns
	// JSON-RPC validation and method dispatch.
	body, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
	if err != nil || len(body) > 64<<10 {
		h.deny(r.Context(), w, event, http.StatusRequestEntityTooLarge, "MCP request exceeded bounds")
		return
	}
	if _, err := mcppolicy.DecodeObject(body); err != nil {
		h.deny(r.Context(), w, event, http.StatusBadRequest, "invalid MCP request JSON")
		return
	}
	message, err := jsonrpc.DecodeMessage(body)
	request, supported := message.(*jsonrpc.Request)
	if err != nil || !supported || !supportedRequest(request) {
		h.deny(r.Context(), w, event, http.StatusBadRequest, "unsupported MCP request envelope")
		return
	}
	var params struct {
		Name string `json:"name"`
	}
	if len(request.Params) != 0 && json.Unmarshal(request.Params, &params) != nil {
		h.deny(r.Context(), w, event, http.StatusBadRequest, "invalid MCP request envelope")
		return
	}
	if request.Method == toolsCallMethod {
		if _, permitted := rules[params.Name]; !permitted {
			event.Operation = toolsCallOperation
			h.deny(r.Context(), w, event, http.StatusForbidden, "MCP tool denied")
			return
		}
	}
	if request.Method != toolsCallMethod {
		// Discovery and notifications have no audit record, pending a
		// decision (ADR 0070). Each tool call records its own.
		gateway.Unrecorded(r.Context(), gateway.UnrecordedMCPDiscovery())
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	limits, _, err := identity.BudgetLimits(capability)
	if err != nil {
		event.Outcome = audit.RefusedBudget
		h.deny(r.Context(), w, event, http.StatusForbidden, "MCP allocation denied")
		return
	}
	if limits.MaxCostMicros > 0 {
		// A monetary cap on an endpoint without pricing refuses every tool
		// call in gateway.Spend; refuse it before connecting upstream.
		err := budget.ErrNoMonetaryPricing
		gateway.RefuseText(r.Context(), w, h.config.AuditLogger, event, gateway.BudgetRefusal(capability, err,
			gateway.Refusal{Status: http.StatusForbidden, Message: err.Error()}))
		return
	}
	meter, err := identity.Meter(r.Context(), h.config.Budgets, capability)
	if err != nil {
		gateway.RefuseText(r.Context(), w, h.config.AuditLogger, event, gateway.BudgetRefusal(capability, err,
			gateway.Refusal{Status: http.StatusForbidden, Message: "MCP allocation denied"}))
		return
	}
	call := newToolCall()
	session, err := h.connect(ctx, registration, call)
	if err != nil {
		h.deny(r.Context(), w, event, http.StatusBadGateway, "MCP upstream connection failed")
		return
	}
	defer func() { _ = session.Close() }()
	server, err := h.prepare(ctx, session, rules, event, meter, call)
	if err != nil {
		// prepare's errors are fixed text or upstream tool names, quoted and
		// bounded, so they can name the fix without echoing upstream content.
		h.deny(r.Context(), w, event, http.StatusBadGateway, fmt.Sprintf("MCP server %q tools unavailable or unsupported: %v", name, err))
		return
	}
	sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 64 << 10, DisableLocalhostProtection: true,
	}).ServeHTTP(w, r.WithContext(ctx))
	// The protocol handler returns as soon as the workload leaves. Let the call
	// end, and its cancellation reach the upstream server, before closing the
	// session.
	if called := call.finish(); request.Method == toolsCallMethod && !called {
		h.recordProtocolRefusal(r, event, params.Name)
	}
}

// recordProtocolRefusal records a tool call the protocol handler refused
// before any tool ran, such as a request without the Accept header it
// requires. Its reply stands; the refusal is recorded here.
func (h *Handler) recordProtocolRefusal(r *http.Request, event audit.Event, tool string) {
	event.Operation, event.Resource = toolsCallOperation, tool
	event.DenyReason, event.Outcome = "MCP tool call refused by the protocol handler", audit.RefusedRequest
	if r.Context().Err() != nil {
		event.Outcome = audit.Cancelled
	}
	gateway.Record(r.Context(), h.config.AuditLogger, event)
}

// The SDK still owns JSON-RPC decoding and dispatch. This request-local tool
// adapter admits its supported calls and notifications before expensive setup;
// retained downstream subscriptions are outside its lifetime and authority.
func supportedRequest(request *jsonrpc.Request) bool {
	switch request.Method {
	case discoverMethod, "initialize", "tools/list", toolsCallMethod, "ping":
		return request.IsCall()
	case "notifications/initialized", cancelledMethod:
		return !request.IsCall()
	default:
		return false
	}
}

func (h *Handler) prepare(ctx context.Context, remote *sdk.ClientSession,
	rules map[string]*mcppolicy.Constraint, event audit.Event, meter *budget.Meter,
	call *toolCall,
) (*sdk.Server, error) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := sdk.NewServer(&sdk.Implementation{Name: "sproozi-mcp", Version: "v0.1.0"}, &sdk.ServerOptions{
		Logger: logger, Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
	})
	seen := map[string]bool{}
	var offered []string
	cursor := ""
	for range 8 {
		tools, err := remote.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("MCP discovery failed")
		}
		for _, tool := range tools.Tools {
			if seen[tool.Name] || len(seen) >= 256 {
				return nil, fmt.Errorf("MCP catalogue exceeded bounds or contains duplicate names")
			}
			seen[tool.Name] = true
			offered = append(offered, tool.Name)
			constraint, permitted := rules[tool.Name]
			if !permitted {
				continue
			}
			schema, resolved, err := compileInput(tool.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("tool %q: %w", tool.Name, err)
			}
			name := tool.Name
			// Copy only supported, non-authoritative discovery metadata. Do not
			// inherit remote parameter/header annotations or execution controls.
			description := tool.Description
			if constraint != nil {
				description += "\nAdditional argument restrictions enforced by Sproozi: " + string(constraint.Schema())
			}
			server.AddTool(&sdk.Tool{Name: name, Description: description, InputSchema: schema},
				func(callCtx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
					workCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					if !call.begin(workCtx) {
						return nil, fmt.Errorf("MCP request has ended")
					}
					defer call.end()
					stop := context.AfterFunc(callCtx, cancel)
					defer stop()
					callEvent := event
					callEvent.Operation, callEvent.Resource = toolsCallOperation, name
					defer func() {
						if h.config.AuditLogger != nil {
							gateway.Record(ctx, h.config.AuditLogger, callEvent)
						}
					}()
					arguments := req.Params.Arguments
					if len(arguments) == 0 {
						arguments = json.RawMessage(`{}`)
					}
					value, err := mcppolicy.DecodeObject(arguments)
					if err != nil || resolved.Validate(value) != nil || (constraint != nil && constraint.Validate(value) != nil) {
						callEvent.DenyReason, callEvent.Outcome = "MCP arguments denied", audit.RefusedPolicy
						return nil, fmt.Errorf("MCP arguments denied")
					}
					if workCtx.Err() != nil {
						callEvent.DenyReason, callEvent.Outcome = "MCP authority or budget unavailable", audit.Cancelled
						return nil, fmt.Errorf("MCP authority or budget unavailable")
					}
					if err := gateway.Spend(budget.WithMeter(workCtx, meter)); err != nil {
						refusal := gateway.BudgetRefusal(api.CapabilityKind(event.Capability), err,
							gateway.Refusal{Message: "MCP authority or budget unavailable"})
						callEvent.DenyReason, callEvent.Outcome = refusal.Message, refusal.Outcome
						if refusal.Code == gateway.BudgetUnavailableCode {
							gateway.RefuseReply(ctx, refusal)
						}
						return nil, errors.New(refusal.Text())
					}
					// Use the parsed, validated value, never raw request headers or
					// metadata. Disable transport retries to avoid duplicate work.
					result, err := remote.CallTool(workCtx, &sdk.CallToolParams{Name: name, Arguments: value})
					if err != nil {
						callEvent.DenyReason, callEvent.Outcome = "MCP upstream call failed", audit.UpstreamFailed
						if errors.Is(ctx.Err(), context.Canceled) || errors.Is(workCtx.Err(), context.Canceled) {
							// The workload left while the tool ran; the parent
							// may know before the call's own context does.
							callEvent.Outcome = audit.Cancelled
						}
						if workCtx.Err() != nil && errors.Is(err, workCtx.Err()) {
							call.awaitCancelNotice()
						}
						return nil, fmt.Errorf("MCP upstream call failed")
					}
					if result.IsError {
						callEvent.DenyReason, callEvent.Outcome = "MCP upstream tool failed", audit.UpstreamFailed
						return nil, fmt.Errorf("MCP upstream tool failed")
					}
					callEvent.Allowed, callEvent.Outcome = true, audit.Served
					return &sdk.CallToolResult{Content: result.Content, StructuredContent: result.StructuredContent, IsError: result.IsError}, nil
				})
		}
		if tools.NextCursor == "" {
			if missing := missingTools(rules, seen); len(missing) > 0 {
				return nil, missingToolsError{missing: missing, offered: offered}
			}
			return server, nil
		}
		cursor = tools.NextCursor
	}
	return nil, fmt.Errorf("MCP pagination exceeded bounds")
}

// missingToolsError reports approved tools the server does not offer. The
// whole server fails closed, as ADR 0001 decided, so a misspelt or renamed
// tool is found on the first call rather than missing silently from the
// agent's list; the message names the fix.
type missingToolsError struct{ missing, offered []string }

func (e missingToolsError) Error() string {
	return fmt.Sprintf("the policy approves %s, which the server does not offer; it offers %s. "+
		"Correct the tool names in the AgentPolicy's mcpServers scope", quoteNames(e.missing), quoteNames(e.offered))
}

func missingTools(rules map[string]*mcppolicy.Constraint, seen map[string]bool) []string {
	var missing []string
	for name := range rules {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// quoteNames lists at most 32 names, quoted so control characters in an
// upstream tool name cannot forge log or message structure.
func quoteNames(names []string) string {
	if len(names) == 0 {
		return "no tools"
	}
	sorted := slices.Sorted(slices.Values(names))
	extra := ""
	if len(sorted) > 32 {
		extra = fmt.Sprintf(" and %d more", len(sorted)-32)
		sorted = sorted[:32]
	}
	quoted := make([]string, len(sorted))
	for i, name := range sorted {
		if len(name) > 128 {
			name = name[:128] + "…"
		}
		quoted[i] = strconv.Quote(name)
	}
	return strings.Join(quoted, ", ") + extra
}

func compileInput(input any) (*jsonschema.Schema, *jsonschema.Resolved, error) {
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > 32<<10 || input == nil {
		return nil, nil, fmt.Errorf("invalid MCP input schema")
	}
	if _, err := mcppolicy.DecodeObject(raw); err != nil {
		return nil, nil, fmt.Errorf("ambiguous MCP input schema")
	}
	var remote jsonschema.Schema
	if err := json.Unmarshal(raw, &remote); err != nil || remote.Type != "object" {
		return nil, nil, fmt.Errorf("MCP input schema must describe an object")
	}
	if err := mcppolicy.CheckSchema(&remote); err != nil {
		return nil, nil, err
	}
	resolved, err := remote.Resolve(nil)
	if err != nil {
		return nil, nil, fmt.Errorf("unsupported MCP input schema")
	}
	return &remote, resolved, nil
}

func (h *Handler) connect(ctx context.Context, registration registration, call *toolCall) (*sdk.ClientSession, error) {
	client := upstream.NewClient(credentialTransport{base: h.transport, registration: registration, call: call},
		upstream.ClientOptions{Timeout: 30 * time.Second})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Connect and discovery share the overall request deadline, so negotiation
	// cannot extend setup by consuming several independent HTTP timeouts. The
	// SDK detaches its connection reader internally; cancellation notifications
	// still have that independent reader until our owned session is closed.
	return sdk.NewClient(&sdk.Implementation{Name: "sproozi-mcp", Version: "v0.1.0"}, &sdk.ClientOptions{Logger: logger}).Connect(
		ctx, &sdk.StreamableClientTransport{Endpoint: registration.endpoint.String(), HTTPClient: client,
			DisableStandaloneSSE: true, MaxRetries: -1}, nil)
}

type credentialTransport struct {
	base         http.RoundTripper
	registration registration
	call         *toolCall
}

func (t credentialTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != t.registration.endpoint.String() {
		return nil, fmt.Errorf("MCP upstream destination changed")
	}
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	r.Header.Del("Proxy-Authorization")
	r.Header.Del("Cookie")
	if t.registration.token != "" {
		r.Header.Set("Authorization", "Bearer "+t.registration.token)
	}
	method := messageMethod(r)
	if method == cancelledMethod {
		defer t.call.cancelNoticeSent()
	}
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("MCP upstream transport failed")
	}
	response.Body = boundedio.NewReader(response.Body, maxResponseBytes)
	if method == toolsCallMethod && response.StatusCode/100 == 2 {
		// The SDK reads any other response before it can send the notice.
		response.Body = callBody{ReadCloser: response.Body, call: t.call}
	}
	return response, nil
}

func (h *Handler) deny(ctx context.Context, w http.ResponseWriter, event audit.Event, status int, reason string) {
	event.DenyReason = reason
	if event.Outcome == "" {
		event.Outcome = gateway.RefusalOutcome(status)
	}
	if event.Outcome == audit.UpstreamFailed && errors.Is(ctx.Err(), context.Canceled) {
		// The workload left while the gateway reached the upstream server,
		// which is why the connection or discovery failed.
		event.Outcome = audit.Cancelled
	}
	if h.config.AuditLogger != nil {
		gateway.Record(ctx, h.config.AuditLogger, event)
	}
	http.Error(w, reason, status)
}
