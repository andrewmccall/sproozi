package kubernetes

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
)

// TestKubernetesRedirectAnswerDoesNotDependOnTheClientPolicy drives an API
// server redirect through the handler with the client-go client the gateway
// builds, once following redirects and once refusing them. The handler
// refuses redirects on its own copy, so the sandbox sees the same answer and
// the gateway's bearer token never reaches the redirect's target.
func TestKubernetesRedirectAnswerDoesNotDependOnTheClientPolicy(t *testing.T) {
	var elsewhere atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the gateway's token reached the redirect's target")
		}
	}))
	defer target.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/next", http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	answer := func(follow bool) [3]string {
		client, err := upstream.NewKubernetesClient(&rest.Config{Host: api.URL, BearerToken: "gateway-token",
			TLSClientConfig: rest.TLSClientConfig{CAData: ca}}, upstream.ClientOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if follow {
			client.CheckRedirect = nil
		}
		u, _ := url.Parse(api.URL)
		handler := NewHandler(HandlerConfig{Upstream: u, Client: client})
		request := httptest.NewRequest(http.MethodGet, demoPodsPath, nil)
		request = request.WithContext(gateway.WithIdentity(request.Context(), identity()))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, request)
		return [3]string{http.StatusText(w.Code), w.Header().Get("Location"), w.Body.String()}
	}
	following, refusing := answer(true), answer(false)
	if following != refusing {
		t.Fatalf("a following client answers %q, a refusing one %q", following, refusing)
	}
	t.Logf("the handler answers %q", refusing)
	if elsewhere.Load() != 0 {
		t.Fatalf("the redirect's target was called %d times", elsewhere.Load())
	}
}
