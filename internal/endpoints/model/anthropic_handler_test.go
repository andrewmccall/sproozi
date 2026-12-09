package model_test

import (
	"encoding/json"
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
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const anthropicSuccess = `{"type":"message","role":"assistant","id":"msg-fixture","model":"claude-fixture","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":2}}`

const testAnthropicSecret = "trusted-secret"

func anthropicFixturePricing() *model.PricingTable {
	return fixturePricing(anthropicFixtureRates())
}

// anthropicFixtureRates is the fixture model's rates: input, cached input and
// output at one micro-dollar a token, and no cache-write rate.
func anthropicFixtureRates() price.Rates {
	return price.Rates{InputMicrosPerMillionTokens: 1000000, CachedInputMicrosPerMillionTokens: 1000000,
		OutputMicrosPerMillionTokens: 1000000}
}

// fixturePricing prices the fixture model at rates.
func fixturePricing(rates price.Rates) *model.PricingTable {
	return &model.PricingTable{Models: map[string]price.Price{"claude-fixture": price.New(rates)}}
}

func TestAnthropicCappedNullableUsageSettlesActualConsumption(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["service_tier"] != "standard_only" {
			t.Errorf("capped request did not pin standard pricing: %v %v", request, err)
		}
		_, _ = io.WriteString(w, strings.Replace(anthropicSuccess, `"output_tokens":2`, `"output_tokens":2,"cache_read_input_tokens":null,"cache_creation_input_tokens":null,"cache_creation":null`, 1))
	}))
	defer upstream.Close()
	identity := testExecutionGrant()
	identity.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 100, MaxCostMicros: 200}
	tracker := budget.NewTracker()
	h := model.NewAnthropicHandler(model.HandlerConfig{
		Pricing:      anthropicFixturePricing(),
		ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret}, UpstreamURL: upstream.URL,
		HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard),
	})
	routes := gateway.Dispatcher{model.AnthropicAuthority: {Capability: api.CapabilityModelInference, Handler: h, Budgets: tracker}}
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{"model":"claude-fixture","max_tokens":2,"cache_control":null,"messages":[{"role":"user","content":"hello"}]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, req)
	state := observedState(t, tracker, testRunUID+"/model.inference")
	if response.Code != 200 || state.UnitsUsed != 22 || state.CostMicros != 22 || state.ReservedUnits != 0 || state.ReservedCostMicros != 0 {
		t.Fatalf("status=%d body=%s state=%+v", response.Code, response.Body.String(), state)
	}
}

// Go keeps the last duplicate key and matches struct fields without regard to
// case. A provider that keeps the first key, or matches exactly, would bill a
// value the cost checks never saw, so ambiguous bodies never reach upstream.
// Only objects the checks decode reject keys that differ only by case.
func TestModelRequestsWithAmbiguousJSONKeysAreDenied(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, anthropicSuccess)
	}))
	defer upstream.Close()
	identity := testExecutionGrant()
	identity.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 100, MaxCostMicros: 200}
	h := model.NewAnthropicHandler(model.HandlerConfig{
		Pricing:      anthropicFixturePricing(),
		ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret}, UpstreamURL: upstream.URL,
		HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard),
	})
	routes := gateway.Dispatcher{model.AnthropicAuthority: {Capability: api.CapabilityModelInference, Handler: h, Budgets: budget.NewTracker()}}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"duplicate nested cache TTL", `{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h","ttl":"5m"}}]}]}`, http.StatusBadRequest},
		{"duplicate top-level key", `{"model":"claude-fixture","max_tokens":2,"max_tokens":1,"messages":[{"role":"user","content":"hello"}]}`, http.StatusBadRequest},
		{"duplicate key in user content", `{"model":"claude-fixture","max_tokens":2,"tools":[{"name":"t","input_schema":{"type":"object","type":"array"}}],"messages":[]}`, http.StatusBadRequest},
		{"case-variant top-level key", `{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}],"Messages":[]}`, http.StatusBadRequest},
		{"trailing value", `{"model":"claude-fixture","max_tokens":2,"messages":[]} {"stream":true}`, http.StatusBadRequest},
		// The checks never decode tool schemas, so their own keys may differ only by case.
		{"case-variant tool schema properties", `{"model":"claude-fixture","max_tokens":2,"tools":[{"name":"t","input_schema":{"type":"object","properties":{"Name":{"type":"string"},"name":{"type":"string"}}}}],"messages":[{"role":"user","content":"hello"}]}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(tc.body))
			req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
			response := httptest.NewRecorder()
			routes.ServeHTTP(response, req)
			forwarded := calls.Load() - before
			if response.Code != tc.status || (forwarded == 1) != (tc.status == http.StatusOK) {
				t.Fatalf("status=%d upstream calls=%d body=%s", response.Code, forwarded, response.Body.String())
			}
		})
	}
}

func TestAnthropicHandlerReplacesCredentialsAndSettlesTotalBeyondOutputBound(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != testAnthropicSecret || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Anthropic-Organization") != "" {
			t.Error("untrusted provider headers escaped")
		}
		if r.Header.Get("Anthropic-Version") != "2023-06-01" {
			t.Error("unsupported protocol version")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicSuccess)
	}))
	defer upstream.Close()
	identity := testExecutionGrant()
	tracker := budget.NewTracker()
	h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret}, UpstreamURL: upstream.URL, HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	routes := gateway.Dispatcher{model.AnthropicAuthority: {Capability: api.CapabilityModelInference, Handler: h, Budgets: tracker}}
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(`{"model":"claude-fixture","max_tokens":2,"messages":[{"role":"user","content":"hello"}]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
	req.Header.Set("x-api-key", "workload-key")
	req.Header.Set("Cookie", "workload-session")
	req.Header.Set("Anthropic-Organization", "workload-account")
	req.Header.Set("Authorization", "Bearer workload-token")
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, req)
	state := observedState(t, tracker, testRunUID+"/model.inference")
	if response.Code != 200 || response.Body.String() != anthropicSuccess || state.UnitsUsed != 22 || state.ReservedUnits != 0 {
		t.Fatalf("status=%d body=%s state=%+v", response.Code, response.Body.String(), state)
	}
}

// A Messages response without usage has reached the workload, so it is
// charged the estimate in both capped dimensions. Both providers then share
// the one model.inference account.
func TestAnthropicResponseWithoutUsageChargesEstimateToSharedBudget(t *testing.T) {
	identity := testExecutionGrant()
	identity.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 100, MaxCostMicros: 200}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == testResponsesPath {
			_, _ = io.WriteString(w, `{"status":"completed","usage":{"total_tokens":3,"input_tokens":2,"output_tokens":1}}`)
			return
		}
		_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"partial output"}]}`)
	}))
	defer upstream.Close()
	tracker := budget.NewTracker()
	config := model.HandlerConfig{Pricing: &model.PricingTable{Models: map[string]price.Price{"claude-fixture": price.New(price.Rates{InputMicrosPerMillionTokens: 1, CachedInputMicrosPerMillionTokens: 1, OutputMicrosPerMillionTokens: 1})}}, ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret}, UpstreamURL: upstream.URL, HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard), Now: fixedClock()}
	h := model.NewAnthropicHandler(config)
	openAI := &model.Handler{Config: config}
	routes := gateway.Dispatcher{
		model.AnthropicAuthority: {Capability: "model.inference", Handler: h, Budgets: tracker},
		"api.openai.com:443":     {Capability: "model.inference", Handler: openAI, Budgets: tracker},
	}
	body := `{"model":"claude-fixture","max_tokens":2,"messages":[]}`
	for _, address := range []string{"https://api.anthropic.com/v1/messages", "https://api.openai.com/v1/responses"} {
		req := httptest.NewRequest(http.MethodPost, address, strings.NewReader(body))
		req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, req)
		if response.Code != 200 {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	// Anthropic: ceil(bytes ÷ 4) of the request as sent, with its pinned
	// service tier, plus the output bound of 2; OpenAI: 3.
	sent := `{"max_tokens":2,"messages":[],"model":"claude-fixture","service_tier":"standard_only"}`
	state := observedState(t, tracker, testRunUID+"/model.inference")
	if want := int64((len(sent)+3)/4 + 2 + 3); calls.Load() != 2 || state.UnitsUsed != want || state.CostMicros != 2 ||
		state.ReservedUnits != 0 || state.ReservedCostMicros != 0 {
		t.Fatalf("calls=%d state=%+v, want %d units", calls.Load(), state, want)
	}
}

func TestAnthropicDeniesUnpricedModelBeforeInference(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	identity := testExecutionGrant()
	identity.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 100, MaxCostMicros: 200}
	h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret}, UpstreamURL: upstream.URL, HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{"model":"unpriced","max_tokens":2,"messages":[]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req)
	if response.Code != 403 || calls.Load() != 0 {
		t.Fatalf("status=%d calls=%d", response.Code, calls.Load())
	}
}

// An output bound so large that its bounded reservation cannot be represented
// is an invalid request: it is refused before anything is reserved, naming
// the field, rather than answered as a budget refusal.
func TestOutputBoundTooLargeToReserveIsInvalidRequest(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, anthropicSuccess)
	}))
	defer upstream.Close()
	tracker := budget.NewTracker()
	h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret},
		UpstreamURL: upstream.URL, HTTPClient: upstream.Client(), AuditLogger: audit.NewLogger(io.Discard)})
	routes := gateway.Dispatcher{model.AnthropicAuthority: {Capability: api.CapabilityModelInference, Handler: h, Budgets: tracker}}
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages",
		strings.NewReader(`{"model":"claude-fixture","max_tokens":9223372036854775807,"messages":[{"role":"user","content":"hi"}]}`))
	req = req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant()))
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	var reply struct {
		Error struct{ Message, Type string } `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &reply)
	if w.Code != http.StatusBadRequest || reply.Error.Type != "invalid_request_error" ||
		!strings.Contains(reply.Error.Message, "max_tokens") || calls.Load() != 0 {
		t.Fatalf("status=%d upstream calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
	}
	if state := observedState(t, tracker, testRunUID+"/model.inference"); state != (budget.State{}) {
		t.Fatalf("budget state = %+v, want nothing reserved or charged", state)
	}
}
