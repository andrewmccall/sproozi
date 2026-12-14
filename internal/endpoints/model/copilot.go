package model

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

const (
	// Copilot's model API, one host per plan, that a client signed in to
	// GitHub calls (ADR 0047).
	CopilotIndividualAuthority = "api.individual.githubcopilot.com:443"
	CopilotBusinessAuthority   = "api.business.githubcopilot.com:443"
	CopilotEnterpriseAuthority = "api.enterprise.githubcopilot.com:443"
	// ProviderCopilot names GitHub Copilot's model API.
	ProviderCopilot = "copilot"
)

// copilotRoutes maps Copilot's model call paths to the inspected operations
// that serve them: OpenAI Responses, Anthropic Messages and chat completions.
var copilotRoutes = map[string]string{
	"/responses":        responsesPath,
	"/chat/completions": chatCompletionsPath,
}

// copilot serves one Copilot model API host. Model calls pass through the
// OpenAI or Anthropic model handler, which inspects and counts them; the model
// catalogue (/meta from Copilot 1.0.106, /models before it) and automatic
// model choice pass through a Relay unchanged; everything else, including
// GitHub's built-in MCP server, agents and telemetry, is refused.
type copilot struct {
	openai, anthropic *Handler
	relay             *Relay
}

// NewCopilotHandler serves a Copilot model API host for a client that signed
// in to GitHub. config.UpstreamURL is that host's origin.
func NewCopilotHandler(config HandlerConfig) http.Handler {
	openai := &Handler{Config: config}
	openai.Config.UpstreamPath = func(path string) string {
		for copilotPath, inspected := range copilotRoutes {
			if path == inspected {
				return copilotPath
			}
		}
		return path
	}
	anthropic := NewAnthropicHandler(config)
	anthropic.Config.KeepClientHeaders = true
	return &copilot{openai: openai, anthropic: anthropic, relay: &Relay{UpstreamURL: config.UpstreamURL,
		HTTPClient: config.HTTPClient, AuditLogger: config.AuditLogger, Service: ProviderCopilot, Auth: config.ProviderAuth,
		Routes: []RelayRoute{{Method: http.MethodGet, Path: "/meta"}, {Method: http.MethodGet, Path: "/models"},
			{Method: http.MethodPost, Path: "/auto"}}}}
}

func (c *copilot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == anthropicMessagesPath {
		c.anthropic.ServeHTTP(w, r)
		return
	}
	if inspected, ok := copilotRoutes[r.URL.Path]; ok && r.Method == http.MethodPost {
		call := r.Clone(r.Context())
		call.URL.Path, call.URL.RawPath = inspected, ""
		c.openai.ServeHTTP(w, call)
		return
	}
	c.relay.ServeHTTP(w, r)
}

// projectCopilotUser builds the answer to GitHub's Copilot user request under
// a gateway-held token from an allowlist: the fields Copilot reads
// (hack/verify/harness-process answers them; ADR 0048), each kept only when it
// has its expected type. Any other field, such as the account's organisations,
// stays at the gateway, including any GitHub adds later (ADR 0086).
func projectCopilotUser(body []byte) ([]byte, error) {
	var user map[string]any
	if err := json.Unmarshal(body, &user); err != nil || user == nil {
		return nil, errors.New("copilot: the user response is not a JSON object")
	}
	projected := map[string]any{}
	for _, name := range []string{"login", "copilot_plan", "access_type_sku"} {
		if value, ok := user[name].(string); ok {
			projected[name] = value
		}
	}
	for _, name := range []string{"chat_enabled", "cli_enabled", "is_mcp_enabled"} {
		if value, ok := user[name].(bool); ok {
			projected[name] = value
		}
	}
	endpoints, _ := user["endpoints"].(map[string]any)
	hosts := map[string]any{}
	for _, name := range []string{"api", "telemetry", "proxy"} {
		if value, ok := endpoints[name].(string); ok && httpsOrigin(value) {
			hosts[name] = value
		}
	}
	if len(hosts) > 0 {
		projected["endpoints"] = hosts
	}
	return json.Marshal(projected)
}

// httpsOrigin reports whether value is an https URL naming only a host.
func httpsOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && (u.Path == "" || u.Path == "/") &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}
