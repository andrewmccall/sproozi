package model_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	workloadOAuthToken = "sk-ant-oat01-harness-own-sign-in"
	workloadOpenAIKey  = "sk-proj-harness-own-key"
	completedStream    = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"total_tokens\":12,\"input_tokens\":9,\"output_tokens\":3}}}\n\n"
)

// workloadRoutes serves one model handler in workload mode behind a Dispatcher.
func workloadRoutes(authority string, handler http.Handler, tracker *budget.Tracker) gateway.Dispatcher {
	return gateway.Dispatcher{authority: {Capability: api.CapabilityModelInference, Handler: handler,
		Budgets: tracker, ProviderCredential: model.ProviderAnthropic}}
}

func TestWorkloadModeForwardsTheHarnessAnthropicSignIn(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workloadOAuthToken || r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			t.Errorf("the harness's own sign-in did not reach the provider: authorization=%q beta=%q",
				r.Header.Get("Authorization"), r.Header.Get("Anthropic-Beta"))
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("cookie or gateway credential reached the provider")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicSuccess)
	}))
	defer upstream.Close()
	tracker := budget.NewTracker()
	h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.Workload{}, UpstreamURL: upstream.URL,
		HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages",
		strings.NewReader(`{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":"hello"}]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant()))
	req.Header.Set("Authorization", "Bearer "+workloadOAuthToken)
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header.Set("Cookie", "workload-session")
	response := httptest.NewRecorder()
	workloadRoutes(model.AnthropicAuthority, h, tracker).ServeHTTP(response, req)
	state := observedState(t, tracker, testRunUID+"/model.inference")
	if response.Code != http.StatusOK || state.UnitsUsed != 22 || state.ReservedUnits != 0 {
		t.Fatalf("status=%d body=%s state=%+v", response.Code, response.Body.String(), state)
	}
}

func TestWorkloadModeForwardsTheHarnessOpenAIKeyAndAccount(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+workloadOpenAIKey || r.Header.Get("OpenAI-Project") != "proj-own" {
			t.Errorf("the harness's own key and project did not reach the provider: authorization=%q project=%q",
				r.Header.Get("Authorization"), r.Header.Get("OpenAI-Project"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedStream)
	}))
	defer upstream.Close()
	tracker := budget.NewTracker()
	h := &model.Handler{Config: model.HandlerConfig{ProviderAuth: modelauth.Workload{}, UpstreamURL: upstream.URL,
		HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)}}
	req := httptest.NewRequest(http.MethodPost, "https://api.openai.com"+testResponsesPath,
		strings.NewReader(`{"model":"test","stream":true}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant()))
	req.Header.Set("Authorization", "Bearer "+workloadOpenAIKey)
	req.Header.Set("OpenAI-Project", "proj-own")
	response := httptest.NewRecorder()
	workloadRoutes(model.OpenAIAuthority, h, tracker).ServeHTTP(response, req)
	state := observedState(t, tracker, testRunUID+"/model.inference")
	if response.Code != http.StatusOK || response.Body.String() != completedStream || state.UnitsUsed != 12 {
		t.Fatalf("status=%d body=%s state=%+v", response.Code, response.Body.String(), state)
	}
}

func TestWorkloadModeRefusesAHarnessThatIsNotSignedIn(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	tracker := budget.NewTracker()
	h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.Workload{}, UpstreamURL: upstream.URL,
		HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages",
		strings.NewReader(`{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":"hello"}]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant()))
	response := httptest.NewRecorder()
	workloadRoutes(model.AnthropicAuthority, h, tracker).ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized || !strings.Contains(response.Body.String(), "sign the harness in") ||
		calls.Load() != 0 {
		t.Fatalf("status=%d body=%s upstream calls=%d", response.Code, response.Body.String(), calls.Load())
	}
	if state, err := tracker.State(testRunUID + "/model.inference"); err == nil && (state.UnitsUsed != 0 || state.ReservedUnits != 0) {
		t.Fatalf("a harness that isn't signed in reserved budget: %+v", state)
	}
}

// signedInProviders serves Anthropic's and OpenAI's model routes as the
// gateway does when each harness signs in itself, behind the leak guard, from
// one upstream that counts the calls reaching it.
func signedInProviders(t *testing.T, events *recordedEvents, calls *atomic.Int32) *gateway.LeakGuard {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == testResponsesPath {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedStream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicSuccess)
	}))
	t.Cleanup(upstream.Close)
	tracker := budget.NewTracker()
	config := model.RouteConfig{Handler: model.HandlerConfig{HTTPClient: upstream.Client(), AuditLogger: events},
		Upstreams: map[string]string{model.AnthropicAuthority: upstream.URL, model.OpenAIAuthority: upstream.URL,
			model.ChatGPTBackendAuthority: upstream.URL}}
	routes := gateway.Dispatcher{}
	for _, name := range []string{model.ProviderAnthropic, model.ProviderOpenAI} {
		provider, _ := model.ProviderFor(name)
		for _, served := range provider.Routes(modelauth.Workload{}, config) {
			if served.Prefix == "" && served.Route.ProviderCredential != "" {
				served.Route.Budgets, served.Route.AuditLogger = tracker, events
				routes[served.Authority] = served.Route
			}
		}
	}
	return gateway.NewLeakGuard(routes, nil)
}

func signedInCall(guard *gateway.LeakGuard, method, url, credential, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req = req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant()))
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, req)
	return response
}

// A run's Anthropic sign-in is refused on OpenAI's forwarding routes, as
// OpenAI's credential or in a model request's body, and each refusal is
// recorded without it. Each provider's own credential keeps working on its
// routes, OpenAI's on both its API and the ChatGPT backend.
func TestWorkloadModeRefusesOneProvidersSignInOnAnothersRoutes(t *testing.T) {
	events := &recordedEvents{}
	var calls atomic.Int32
	guard := signedInProviders(t, events, &calls)
	anthropicCall := `{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":"hello"}]}`
	if response := signedInCall(guard, http.MethodPost, "https://api.anthropic.com/v1/messages", workloadOAuthToken,
		anthropicCall); response.Code != http.StatusOK {
		t.Fatalf("Anthropic's own sign-in: status=%d body=%s", response.Code, response.Body)
	}
	events.taken()
	calls.Store(0)

	for name, call := range map[string]struct{ credential, body string }{
		"as OpenAI's credential": {workloadOAuthToken, `{"model":"test","stream":true}`},
		"in the body":            {workloadOpenAIKey, `{"model":"test","stream":true,"input":"` + workloadOAuthToken + `"}`},
	} {
		response := signedInCall(guard, http.MethodPost, "https://api.openai.com"+testResponsesPath, call.credential, call.body)
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "credential_leak_denied") ||
			strings.Contains(response.Body.String(), workloadOAuthToken) {
			t.Fatalf("%s: status=%d body=%s", name, response.Code, response.Body)
		}
		recorded := events.taken()
		if len(recorded) != 1 || recorded[0].Allowed || recorded[0].Outcome != audit.RefusedPolicy ||
			!strings.Contains(recorded[0].DenyReason, "provider credential") {
			t.Fatalf("%s: recorded %+v, want one policy refusal", name, recorded)
		}
		if line := fmt.Sprintf("%+v", recorded[0]); strings.Contains(line, workloadOAuthToken) {
			t.Fatalf("%s: the record carries the credential: %s", name, line)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("%d refused calls reached a provider", calls.Load())
	}

	if response := signedInCall(guard, http.MethodPost, "https://api.openai.com"+testResponsesPath, workloadOpenAIKey,
		`{"model":"test","stream":true}`); response.Code != http.StatusOK {
		t.Fatalf("OpenAI's own credential on its API: status=%d body=%s", response.Code, response.Body)
	}
	if response := signedInCall(guard, http.MethodGet, "https://chatgpt.com/backend-api/codex/models", workloadOpenAIKey,
		""); response.Code != http.StatusOK {
		t.Fatalf("OpenAI's own credential on the ChatGPT backend: status=%d body=%s", response.Code, response.Body)
	}
	if response := signedInCall(guard, http.MethodPost, "https://api.anthropic.com/v1/messages", workloadOAuthToken,
		anthropicCall); response.Code != http.StatusOK {
		t.Fatalf("Anthropic's own sign-in after the refusals: status=%d body=%s", response.Code, response.Body)
	}
}
