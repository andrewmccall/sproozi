package model_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	accountOrg     = "org-ADMINISTRATORFIXTURE0123"
	accountProject = "proj_ADMINISTRATORFIXTURE0123"
	// rateLimited is OpenAI's rate limit error, whose message names the
	// organisation of the key and the wait that Codex reads.
	rateLimited = `{"message":"Rate limit reached for gpt-fixture in organization ` + accountOrg +
		` on tokens per min (TPM): Limit 30000, Used 22999, Requested 12528. Please try again in 11.054s. Visit https://platform.example.test.",` +
		`"type":"tokens","param":null,"code":"rate_limit_exceeded"}`
	withheldText = "the model provider rejected the request; the gateway withholds the provider's message"
)

// providerAnswer sends one harness call that the provider answers with
// status and body, and returns the harness's response and the
// administrator's diagnostics.
func providerAnswer(t *testing.T, auth modelauth.Authenticator, method, path, request string, status int,
	contentType, body string) (*httptest.ResponseRecorder, []model.ResponseDiagnostic) {
	t.Helper()
	var diagnostics []model.ResponseDiagnostic
	config := model.HandlerConfig{AuditLogger: &recordedEvents{}, UpstreamURL: testModelUpstream, ProviderAuth: auth,
		Logger:      slog.New(slog.DiscardHandler),
		Diagnostics: func(d model.ResponseDiagnostic) { diagnostics = append(diagnostics, d) },
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := modelResponse(r, body)
			response.StatusCode = status
			response.Header.Set(contentTypeHeader, contentType)
			response.Header.Set("Content-Length", "1")
			response.Header.Set("Retry-After", "7")
			response.Header.Set("X-Error-Json", "eyJlcnJvciI6e319")
			return response, nil
		})}}
	var handler http.Handler = &model.Handler{Config: config}
	authority := model.OpenAIAuthority
	if path == testMessagesPath {
		handler, authority = model.NewAnthropicHandler(config), model.AnthropicAuthority
	}
	provider := ""
	if auth.Mode() == modelauth.WorkloadMode {
		provider = model.ProviderOpenAI
	}
	routes := gateway.Dispatcher{authority: {Capability: api.CapabilityModelInference, Handler: handler,
		Budgets: budget.NewTracker(), AuditLogger: config.AuditLogger, ProviderCredential: provider}}
	req := httptest.NewRequest(method, "https://"+strings.TrimSuffix(authority, ":443")+path, strings.NewReader(request))
	req.Header.Set("Authorization", "Bearer harness-fixture-token")
	response := httptest.NewRecorder()
	routes.ServeHTTP(response, req.WithContext(gateway.WithIdentity(req.Context(), testExecutionGrant())))
	return response, diagnostics
}

// Under a gateway-held credential a provider's error reaches the sandbox
// without the text that names the administrator's account, however the
// provider sends it, and with what a client acts on. The administrator's
// diagnostics keep the text.
func TestGatewayHeldCredentialWithholdsTheProvidersErrorText(t *testing.T) {
	events := fixtureEvents(t, "responses-reasoning.sse")
	created, completed := events[0], strings.Join(events, "")
	failed := "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":9,\"response\":{\"id\":\"resp_fixture\"," +
		"\"status\":\"failed\",\"error\":" + rateLimited + ",\"usage\":null}}\n\n"
	flat := "event: error\ndata: " + strings.Replace(rateLimited, `"type":"tokens"`, `"type":"error"`, 1) + "\n\n"
	nested := "event: error\ndata: {\"type\":\"error\",\"error\":" + rateLimited + "}\n\n"
	const delay = withheldText + ". Please try again in 11.054s."
	const noAccess = `{"error":{"message":"Project ` + "`" + accountProject + "`" + ` does not have access to model ` + "`m`" +
		`","type":"invalid_request_error","param":"model","code":"model_not_found"}}`
	for _, tc := range []struct {
		name, method, path, request string
		status                      int
		contentType, body           string
		want                        []string
	}{
		{"rate limit", http.MethodPost, chatPath, chatBody, http.StatusTooManyRequests, jsonMediaType, `{"error":` + rateLimited + `}`,
			[]string{`{"error":{"message":"` + delay + `","type":"tokens","param":null,"code":"rate_limit_exceeded"}}`}},
		{"model access", http.MethodPost, chatPath, chatBody, http.StatusForbidden, jsonMediaType, noAccess,
			[]string{`{"error":{"message":"` + withheldText + `","type":"invalid_request_error","param":"model","code":"model_not_found"}}`}},
		{"model discovery", http.MethodGet, testModelsPath, "", http.StatusForbidden, jsonMediaType, noAccess,
			[]string{`"code":"model_not_found"`}},
		{"ChatGPT plan limit", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusTooManyRequests, jsonMediaType,
			`{"error":{"type":"usage_limit_reached","message":"` + accountOrg + `","plan_type":"pro","resets_at":1797724800,"resets_in_seconds":90}}`,
			[]string{`"type":"usage_limit_reached"`, `"resets_at":1797724800,"resets_in_seconds":90`}},
		{"ChatGPT detail", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusForbidden, jsonMediaType,
			`{"detail":{"code":"invalid_workspace_selected","message":"` + accountOrg + `"}}`, []string{`"code":"invalid_workspace_selected"`}},
		{"identifiers as type, code and param", http.MethodPost, chatPath, chatBody, http.StatusForbidden, jsonMediaType,
			`{"error":{"message":"no","type":"` + accountOrg + `","param":"` + accountProject + `","code":"proj_administratorfixture0123456789"}}`,
			[]string{`"type":null,"param":null,"code":null`}},
		{"HTML", http.MethodPost, chatPath, chatBody, http.StatusBadGateway, "text/html", "<html>" + accountOrg + "</html>",
			[]string{`{"error":{"message":"` + withheldText + `","type":null,"param":null,"code":null}}`}},
		{"failed response as JSON", http.MethodPost, testResponsesPath, `{"model":"test"}`, http.StatusOK, jsonMediaType,
			`{"id":"resp_fixture","status":"failed","error":` + rateLimited + `,"output":[]}`,
			[]string{`{"id":"resp_fixture","status":"failed","error":{"message":"` + delay, `"code":"rate_limit_exceeded"},"output":[]}`}},
		{"response.failed", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream, created + failed,
			[]string{created + "event: response.failed\ndata: {", `"sequence_number":9`, `"error":{"message":"` + delay, `"code":"rate_limit_exceeded"},"usage":null}}` + "\n\n"}},
		{"error event", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream, created + flat,
			[]string{created + "event: error\ndata: {", delay, `"type":"error"`, `"code":"rate_limit_exceeded"`}},
		{"nested error event with CRLF", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			created + strings.ReplaceAll(nested, "\n", "\r\n"), []string{created + "event: error\ndata: {", delay, `"type":"tokens"`}},
		{"error event without a type", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			created + "data: {\"error\":" + rateLimited + "}\n\n", []string{"event: error\ndata: {", `"code":"rate_limit_exceeded"`}},
		{"error event that the stream ends inside", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			created + strings.TrimSpace(flat), []string{created + "event: error\ndata: {", `"code":"rate_limit_exceeded"`}},
		{"unreadable event", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			created + "data: " + accountOrg + "\n\n", []string{created + "event: error\ndata: {", withheldText}},
		{"plain JSON error in a stream", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			`{"error":` + rateLimited + `}`, nil},
		{"error event after the terminal event", http.MethodPost, testResponsesPath, responsesStreamRequest, http.StatusOK, eventStream,
			completed + nested + "data: [DONE]\n\n", []string{completed + "event: error\ndata: {", "data: [DONE]\n\n"}},
		{"Anthropic error event", http.MethodPost, testMessagesPath, anthropicStreamRequest, http.StatusOK, eventStream,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"" + accountOrg + "\"}}\n\n",
			[]string{"event: error\ndata: {", `"type":"rate_limit_error"`, withheldText}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, auth := range []modelauth.Authenticator{modelauth.APIKey{Key: recordOpenAIKey}, modelauth.Token{Value: "token-fixture"}} {
				response, diagnostics := providerAnswer(t, auth, tc.method, tc.path, tc.request, tc.status, tc.contentType, tc.body)
				got := response.Body.String()
				if response.Code != tc.status || strings.Contains(strings.ToLower(got), "administratorfixture") {
					t.Fatalf("%s: the sandbox received %d %s", auth.Mode(), response.Code, got)
				}
				for _, want := range tc.want {
					if !strings.Contains(got, want) {
						t.Errorf("%s: the sandbox received %s\nwithout %s", auth.Mode(), got, want)
					}
				}
				if tc.path != testMessagesPath && (response.Header().Get("Retry-After") != "7" ||
					response.Header().Get("X-Error-Json") != "" || response.Header().Get("Content-Length") != "") {
					t.Errorf("%s: headers = %v", auth.Mode(), response.Header())
				}
				if len(diagnostics) != 1 {
					t.Errorf("%s: diagnostics = %+v", auth.Mode(), diagnostics)
				} else if strings.HasPrefix(tc.name, "rate limit") || strings.HasPrefix(tc.name, "failed response") || tc.name == "response.failed" {
					if !strings.Contains(diagnostics[0].ErrorMessage, accountOrg) {
						t.Errorf("%s: the administrator's diagnostics lost the message: %+v", auth.Mode(), diagnostics[0])
					}
				}
			}
			if tc.path == testMessagesPath {
				return
			}
			// The harness's own sign-in reads its own account's errors.
			response, _ := providerAnswer(t, modelauth.Workload{}, tc.method, tc.path, tc.request, tc.status, tc.contentType, tc.body)
			if got := response.Body.String(); got != tc.body || response.Header().Get("X-Error-Json") == "" {
				t.Errorf("with the harness's own sign-in it received %s, want %s", got, tc.body)
			}
		})
	}
}

// The gateway's messages keep the words clients act on: OpenCode finds a full
// context by its text, and Codex an unreadable image.
func TestWithheldErrorsKeepTheWordsClientsActOn(t *testing.T) {
	for message, want := range map[string]string{
		`"message":"Your input exceeds the context window of this model.","code":"context_length_exceeded"`:    "exceeds the context window",
		`"message":"This model's maximum context length is 128000 tokens.","code":null`:                        "exceeds the context window",
		`"message":"prompt token count of 9 exceeds the limit of 8","code":"model_max_prompt_tokens_exceeded"`: "exceeds the context window",
		`"message":"The image data you provided does not represent a valid image. ` + accountOrg + `"`:         "The image data you provided does not represent a valid image",
		`"message":"Slow down. Try again in 20 MS"`:                                                            "Please try again in 20ms.",
	} {
		response, _ := providerAnswer(t, modelauth.APIKey{Key: recordOpenAIKey}, http.MethodPost, chatPath, chatBody,
			http.StatusBadRequest, jsonMediaType, `{"error":{`+message+`}}`)
		if got := response.Body.String(); !strings.Contains(got, want) || strings.Contains(got, accountOrg) {
			t.Errorf("%s: the sandbox received %s", message, got)
		}
	}
}

// A successful response is relayed byte for byte under a gateway-held key.
func TestGatewayHeldCredentialLeavesSuccessfulResponsesAlone(t *testing.T) {
	stream := fixture(t, "responses-reasoning.sse")
	for _, tc := range []struct{ path, request, contentType, body string }{
		{testResponsesPath, responsesStreamRequest, eventStream, stream},
		{testResponsesPath, responsesStreamRequest, eventStream, strings.ReplaceAll(stream, "\n", "\r\n")},
		{chatPath, chatBody, jsonMediaType, chatSuccess},
		{testResponsesPath, `{"model":"test"}`, jsonMediaType,
			`{ "status":"completed", "error": null, "usage":{"total_tokens":7,"input_tokens":5,"output_tokens":2}}`},
	} {
		response, _ := providerAnswer(t, modelauth.APIKey{Key: recordOpenAIKey}, http.MethodPost, tc.path, tc.request,
			http.StatusOK, tc.contentType, tc.body)
		if got, _ := io.ReadAll(response.Body); !bytes.Equal(got, []byte(tc.body)) {
			t.Errorf("the sandbox received %s, want %s", got, tc.body)
		}
	}
}
