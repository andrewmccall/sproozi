package modelauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
)

// TestChatGPTRefreshNeverFollowsARedirect: a token endpoint that redirects
// must not carry the refresh token to the redirect's target, whichever client
// the authenticator was given. A redirect is a held failure. Guards:
// NewChatGPT and NewRefreshClient.
func TestChatGPTRefreshNeverFollowsARedirect(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound} {
		for name, client := range map[string]*http.Client{"plain client": {}, "refresh client": NewRefreshClient()} {
			t.Run(http.StatusText(status)+"/"+name, func(t *testing.T) {
				var stolen atomic.Int32
				elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					stolen.Add(1)
					_, _ = w.Write([]byte(renewedBody))
				}))
				defer elsewhere.Close()
				endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, elsewhere.URL+"/oauth/token", status)
				}))
				defer endpoint.Close()
				auth := NewChatGPT(expiredStore(), client)
				auth.tokenEndpoint = endpoint.URL
				withClock(auth)
				_, err := authorizeOnce(auth)
				if stolen.Load() != 0 {
					t.Fatal("the refresh followed the redirect to another host")
				}
				if err == nil || auth.refresh.current() != refreshHeld || strings.Contains(err.Error(), "127.0.0.1") {
					t.Fatalf("state = %q, err = %v", auth.refresh.current(), err)
				}
			})
		}
	}
	for _, name := range upstream.ProxyVariables {
		t.Setenv(name, "")
	}
	t.Setenv(upstream.HTTPSProxyEnv, "http://proxy.invalid:3128")
	client := NewRefreshClient()
	if client.Timeout != refreshTimeout {
		t.Fatalf("refresh client timeout = %s, want %s", client.Timeout, refreshTimeout)
	}
	// The refresh uses the gateway's proxy variables (ADR 0075).
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("refresh transport is %T", client.Transport)
	}
	req, _ := http.NewRequest(http.MethodPost, Issuer+"/oauth/token", nil)
	if proxy, err := transport.Proxy(req); err != nil || proxy == nil || proxy.Host != "proxy.invalid:3128" {
		t.Fatalf("the refresh client's proxy = %v, %v; want the environment's", proxy, err)
	}
}
