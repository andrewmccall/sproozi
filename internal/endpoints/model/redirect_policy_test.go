package model_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/andrewmccall/sproozi/internal/audit"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

// redirectAnswer is what a harness sees from one handler when the provider
// answers with a redirect to another host.
type redirectAnswer struct {
	status   int
	location string
	body     string
}

// TestProviderRedirectAnswerDoesNotDependOnTheClientPolicy drives a provider
// redirect through the model handler and the sign-in and account relay, once
// with a client that follows redirects and once with one that refuses them.
// Each handler refuses redirects on its own copy of the client, so the
// harness sees the same answer either way and the redirect's target is never
// called, with or without a gateway-held credential.
func TestProviderRedirectAnswerDoesNotDependOnTheClientPolicy(t *testing.T) {
	var elsewhere atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("a credential reached the redirect's target")
		}
	}))
	defer target.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/next", http.StatusFound)
	}))
	defer provider.Close()
	serve := func(follow bool) map[string]redirectAnswer {
		client := upstream.NewClient(provider.Client().Transport, upstream.ClientOptions{})
		if follow {
			client.CheckRedirect = nil
		}
		answers := map[string]redirectAnswer{}
		record := func(name string, h http.Handler, r *http.Request) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			answers[name] = redirectAnswer{w.Code, w.Header().Get("Location"), w.Body.String()}
		}
		handler := newHandler(t, testExecutionGrant(), provider.URL)
		handler.Config.HTTPClient = client
		record("model handler", handler,
			httptest.NewRequest(http.MethodPost, testResponsesPath, strings.NewReader(`{"model":"test","stream":true}`)))
		record("sign-in relay", model.NewAnthropicSignInHandler(provider.URL, client, audit.NewLogger(io.Discard)),
			signInRequest(http.MethodPost, "https://platform.claude.com/v1/oauth/token", refreshBody))
		account := model.NewAnthropicSignInHandler(provider.URL, client, audit.NewLogger(io.Discard))
		account.Auth = modelauth.APIKey{Key: "sk-gateway-held"}
		record("relay with a gateway-held credential", account,
			signInRequest(http.MethodPost, "https://platform.claude.com/v1/oauth/token", refreshBody))
		return answers
	}
	following, refusing := serve(true), serve(false)
	for name, answer := range refusing {
		if following[name] != answer {
			t.Errorf("%s: a following client answers %+v, a refusing one %+v", name, following[name], answer)
		}
		t.Logf("%s answers %d", name, answer.status)
	}
	if elsewhere.Load() != 0 {
		t.Fatalf("the redirect's target was called %d times", elsewhere.Load())
	}
	// The following client, used directly, does follow: the handlers'
	// answers above are their own refusal, not a fixture that never redirects.
	response, err := (&http.Client{Transport: provider.Client().Transport}).Get(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if elsewhere.Load() != 1 {
		t.Fatalf("a following client reached the redirect's target %d times, want 1", elsewhere.Load())
	}
}
