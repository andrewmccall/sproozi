package model_test

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/audit"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const copilotAdministratorToken = "gho_administrator"

// copilotHeldRelay is Copilot's account relay under a gateway-held GitHub
// token, forwarding to upstream, with what it audits.
func copilotHeldRelay(t *testing.T, upstream *httptest.Server) (*model.Relay, *captureWriter) {
	t.Helper()
	provider, _ := model.ProviderFor(model.ProviderCopilot)
	events := &captureWriter{}
	relay := provider.AccountRelay(modelauth.Token{Value: copilotAdministratorToken}, upstream.Client(), events)
	relay.UpstreamURL = upstream.URL
	return relay, events
}

// Under a gateway-held token the account routes are the four recorded GET
// paths and nothing else: GitHub's Copilot token exchange, which would hand
// the workload a credential derived from the administrator's token, and any
// other path under either namespace are refused by policy and audited.
func TestCopilotGatewayTokenServesOnlyRecordedAccountPaths(t *testing.T) {
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer "+copilotAdministratorToken {
			t.Errorf("%s did not carry the gateway's token", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"token":"tid=admin;sku=copilot_enterprise:secret","expires_at":1}`)
	}))
	defer upstream.Close()
	relay, events := copilotHeldRelay(t, upstream)
	for _, path := range []string{"/copilot_internal/v2/token", "/copilot_internal/v2/token?x=1",
		"/copilot_internal/made_up", "/copilot/made_up", "/copilot_internal/user?client_version=fixture",
		"/copilot/mcp_registry?client_version=fixture", "/copilot_internal/team_customizations?x=1"} {
		w := httptest.NewRecorder()
		relay.ServeHTTP(w, signInRequest(http.MethodGet, "https://api.github.com"+path, ""))
		last := events.events[len(events.events)-1]
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "secret") || len(seen) != 0 {
			t.Fatalf("%s: status=%d body=%q upstream saw %q", path, w.Code, w.Body.String(), seen)
		}
		if want := audit.RefusedPolicy; !strings.Contains(path, "?") && last.Outcome != want {
			t.Fatalf("%s: audit outcome %q, want %q", path, last.Outcome, want)
		}
	}
	for _, path := range []string{"/copilot_internal/managed_settings?client_id=github%2Fcli",
		"/copilot_internal/team_customizations", "/copilot/mcp_registry"} {
		w := httptest.NewRecorder()
		relay.ServeHTTP(w, signInRequest(http.MethodGet, "https://api.github.com"+path, ""))
		if w.Code != http.StatusOK || seen[len(seen)-1] != path {
			t.Fatalf("%s was not relayed: %d %q", path, w.Code, seen)
		}
	}
}

// Under a gateway-held token, /copilot_internal/user is answered with a body
// the gateway builds from the fields Copilot reads, each of its expected
// type; every other field GitHub returns, such as the account's
// organisations, stays at the gateway.
func TestCopilotGatewayTokenProjectsTheUserResponse(t *testing.T) {
	var body string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()
	relay, _ := copilotHeldRelay(t, upstream)
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		relay.ServeHTTP(w, signInRequest(http.MethodGet, "https://api.github.com/copilot_internal/user", ""))
		return w
	}
	body = `{"login":"administrator","copilot_plan":"enterprise","access_type_sku":"copilot_enterprise_seat",
		"chat_enabled":true,"cli_enabled":"yes","is_mcp_enabled":false,
		"organization_list":[{"login":"secret-org"}],"analytics_tracking_id":"secret-id","token":"secret",
		"endpoints":{"api":"https://api.enterprise.githubcopilot.com","telemetry":"not a url",
			"proxy":"https://user:secret@proxy.example","origin-tracker":"https://secret.example"}}`
	w := get()
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s: %v", w.Code, w.Body.String(), err)
	}
	want := map[string]any{"login": "administrator", "copilot_plan": "enterprise",
		"access_type_sku": "copilot_enterprise_seat", "chat_enabled": true, "is_mcp_enabled": false,
		"endpoints": map[string]any{"api": "https://api.enterprise.githubcopilot.com"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projection = %v, want %v (keys %v)", got, want, slices.Sorted(maps.Keys(got)))
	}
	for name, refused := range map[string]string{
		"not an object": `["login"]`,
		"not JSON":      `login`,
		"over 64 KiB":   `{"login":"` + strings.Repeat("a", 64<<10) + `"}`,
	} {
		body = refused
		if w := get(); w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "login") {
			t.Fatalf("%s: status=%d body=%.80q", name, w.Code, w.Body.String())
		}
	}
	body = `{"message":"Bad credentials","login":"administrator"}`
	upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, body)
	})
	if w := get(); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "administrator") {
		t.Fatalf("refusal: status=%d body=%q", w.Code, w.Body.String())
	}
}

// With the harness's own sign-in the token is the workload's already, so
// every GET under both namespaces is still relayed unchanged.
func TestCopilotOwnSignInKeepsTheAccountNamespaces(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"login":"harness","organization_list":[]}`)
	}))
	defer upstream.Close()
	provider, _ := model.ProviderFor(model.ProviderCopilot)
	relay := provider.AccountRelay(modelauth.Workload{}, upstream.Client(), audit.NewLogger(io.Discard))
	relay.UpstreamURL = upstream.URL
	for _, path := range []string{"/copilot_internal/user", "/copilot/future/account"} {
		w := httptest.NewRecorder()
		relay.ServeHTTP(w, signInRequest(http.MethodGet, "https://api.github.com"+path, ""))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "organization_list") {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

// Copilot's model list and automatic model choice reach GitHub with the
// gateway-held token, as its model calls do, not the harness's placeholder.
func TestCopilotModelHostRelayUsesTheGatewayToken(t *testing.T) {
	var auth []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer upstream.Close()
	h := model.NewCopilotHandler(model.HandlerConfig{ProviderAuth: modelauth.Token{Value: copilotAdministratorToken},
		UpstreamURL: upstream.URL, HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	for _, c := range []struct{ method, path string }{{http.MethodGet, "/meta"}, {http.MethodGet, "/models"},
		{http.MethodPost, "/auto"}} {
		r := signInRequest(c.method, "https://api.individual.githubcopilot.com"+c.path, "{}")
		r.Header.Set("Authorization", "Bearer gho_sprooziworkerplaceholder0000000000")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || auth[len(auth)-1] != "Bearer "+copilotAdministratorToken {
			t.Fatalf("%s %s: status=%d upstream Authorization=%q", c.method, c.path, w.Code, auth)
		}
	}
}
