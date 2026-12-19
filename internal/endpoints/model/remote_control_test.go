package model_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	remoteSession   = "/v1/code/sessions/cse_01Fixture"
	remoteWorker    = remoteSession + "/worker"
	remoteWorkerJWT = "fixture-worker-token"
	remotePrompt    = "fixture phone prompt"
)

var remoteRequests = []string{
	"GET /api/oauth/profile", "GET /api/oauth/claude_cli/roles", "POST /v1/code/sessions",
	"GET " + remoteSession, "POST " + remoteSession + "/client/presence",
	"POST " + remoteSession + "/bridge", "GET " + remoteWorker, "PUT " + remoteWorker,
	"GET " + remoteWorker + "/events/stream?from_sequence_num=7", "POST " + remoteWorker + "/events",
	"POST " + remoteWorker + "/events/delivery", "POST " + remoteWorker + "/heartbeat",
	"POST /v1/sessions/session_01Fixture/archive", "POST /v1/sessions/session_01Fixture/unarchive",
}

// remoteGateway serves the Anthropic model route as the gateway composes it.
// access is the session's, read live; nil is a gateway that offers none.
func remoteGateway(t *testing.T, access func() model.RemoteAccess, auth modelauth.Authenticator, upstream string,
	logs io.Writer,
) *httptest.Server {
	t.Helper()
	config := model.RouteConfig{
		Handler:   model.HandlerConfig{HTTPClient: http.DefaultClient, AuditLogger: audit.NewLogger(logs)},
		Upstreams: map[string]string{model.AnthropicAuthority: upstream}}
	if access != nil {
		config.Remote = func(_ context.Context, grant *gateway.ExecutionGrant) model.RemoteAccess {
			if grant.Execution.UID != testExecutionGrant().Execution.UID {
				return model.RemoteNone
			}
			return access()
		}
	}
	provider, _ := model.ProviderFor(model.ProviderAnthropic)
	var handler http.Handler
	for _, served := range provider.Routes(auth, config) {
		if served.Authority == model.AnthropicAuthority {
			handler = served.Route.Handler
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), testExecutionGrant())))
	}))
	t.Cleanup(server.Close)
	return server
}

func remoteCall(t *testing.T, server *httptest.Server, request, body string) *http.Response {
	t.Helper()
	method, target, _ := strings.Cut(request, " ")
	r, err := http.NewRequest(method, server.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+remoteWorkerJWT)
	r.Header.Set("Cookie", "browser-session")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// Remote control needs a forwarded sign-in and a person who switched it on
// for this session. Without either nothing is sent upstream.
func TestRemoteControlIsOffByDefaultAndForOtherSessions(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer upstream.Close()
	on, none := func() model.RemoteAccess { return model.RemoteOn }, func() model.RemoteAccess { return model.RemoteNone }
	for name, server := range map[string]*httptest.Server{
		"no switch in the gateway": remoteGateway(t, nil, modelauth.Workload{}, upstream.URL, io.Discard),
		"can't have it":            remoteGateway(t, none, modelauth.Workload{}, upstream.URL, io.Discard),
		"gateway-held API key":     remoteGateway(t, on, modelauth.AnthropicAPIKey{Key: "k"}, upstream.URL, io.Discard),
	} {
		for _, request := range remoteRequests {
			if response := remoteCall(t, server, request, ""); response.StatusCode < 400 {
				t.Errorf("%s: %s answered %d", name, request, response.StatusCode)
			}
		}
	}
	if calls != 0 {
		t.Fatalf("%d refused requests reached Anthropic", calls)
	}
}

func TestRemoteControlServesOnlyItsRecordedRequests(t *testing.T) {
	var reached []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer "+remoteWorkerJWT || r.Header.Get("Cookie") != "" {
			t.Errorf("%s: wrong credential headers", r.URL.Path)
		}
		if len(r.TransferEncoding) > 0 && r.Method == http.MethodGet {
			t.Errorf("%s: GET sent a chunked body", r.URL.Path)
		}
		w.Header().Set("Set-Cookie", "upstream")
		_, _ = io.Copy(w, r.Body)
	}))
	defer upstream.Close()
	var logs bytes.Buffer
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, &logs)
	for _, request := range remoteRequests {
		body := ""
		if !strings.HasPrefix(request, "GET ") {
			body = remotePrompt
		}
		if strings.HasPrefix(request, "POST /v1/sessions/") {
			body = "{}"
		}
		response := remoteCall(t, server, request, body)
		got, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK || string(got) != body || response.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s answered %d %q", request, response.StatusCode, got)
		}
	}
	if strings.Join(reached, "\n") != strings.Join(remoteRequests, "\n") {
		t.Fatalf("upstream saw %q", reached)
	}
	for _, request := range []string{
		"DELETE /v1/code/sessions", "GET /v1/code/sessions", "POST /v1/code/sessions?x=1", "DELETE " + remoteSession,
		"POST " + remoteWorker + "/events/stream", "GET /v1/code/sessions/../../api/oauth/profile/worker",
		"POST /v1/code/sessions/cse_01Fixture%2Fbridge", "POST /v1/code/sessions/other/bridge",
		"GET /v1/sessions/session_01Fixture/unarchive", "POST /v1/sessions/cse_01Fixture/unarchive",
		"POST /v1/sessions/session_01Fixture/unarchive?x=1", "POST /v1/sessions/session_01Fixture",
		"POST /v1/files", "GET /api/oauth/profile?x=1", "POST /api/event_logging/batch", "GET /v1/sessions",
	} {
		if response := remoteCall(t, server, request, ""); response.StatusCode != http.StatusForbidden {
			t.Errorf("%s answered %d", request, response.StatusCode)
		}
	}
	for _, body := range []string{"", "{} ", `{"title":"x"}`} {
		response := remoteCall(t, server, "POST /v1/sessions/session_01Fixture/unarchive", body)
		if response.StatusCode != http.StatusBadRequest {
			t.Errorf("unarchive with body %q answered %d", body, response.StatusCode)
		}
	}
	if len(reached) != len(remoteRequests) {
		t.Fatalf("an unlisted request reached Anthropic: %q", reached[len(remoteRequests):])
	}
	if !strings.Contains(logs.String(), "POST "+remoteSession+"/bridge") {
		t.Error("a served request does not name its method and path")
	}
	for _, private := range []string{remoteWorkerJWT, remotePrompt, "from_sequence_num", "x=1"} {
		if strings.Contains(logs.String(), private) {
			t.Errorf("the audit stream holds %q", private)
		}
	}
}

// Prompts arrive on a stream that stays open, so each event must
// pass before the response ends.
func TestRemoteControlStreamsEventsAsTheyArrive(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		<-release
	}))
	defer upstream.Close()
	defer close(release)
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	response := remoteCall(t, server, "GET "+remoteWorker+"/events/stream", "")
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	if err != nil || line != "data: first\n" || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("read %q: %v", line, err)
	}
}

// Switching remote control off refuses the next request and ends the stream
// that carries prompts, whatever the harness does.
func TestRemoteControlOffCutsTheOpenStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	var on atomic.Bool
	on.Store(true)
	server := remoteGateway(t, func() model.RemoteAccess {
		if on.Load() {
			return model.RemoteOn
		}
		return model.RemoteOffered
	}, modelauth.Workload{}, upstream.URL, io.Discard)
	response := remoteCall(t, server, "GET "+remoteWorker+"/events/stream", "")
	on.Store(false)
	started := time.Now()
	_, _ = io.Copy(io.Discard, response.Body)
	// A stop settles for two seconds after it switched remote control off.
	if waited := time.Since(started); waited >= 2*time.Second {
		t.Fatalf("the stream stayed open for %s", waited)
	}
	if response = remoteCall(t, server, "POST "+remoteSession+"/bridge", ""); response.StatusCode != http.StatusForbidden {
		t.Fatalf("a request after the switch answered %d", response.StatusCode)
	}
}

// A harness reads its account as it starts, before anyone can switch remote
// control on. A session that could have it gets those reads and nothing else.
func TestRemoteControlServesOnlyTheStartReadsBeforeTheSwitch(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer upstream.Close()
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOffered }, modelauth.Workload{},
		upstream.URL, io.Discard)
	for _, request := range remoteRequests {
		start := strings.HasPrefix(request, "GET /api/oauth/")
		if served := remoteCall(t, server, request, "").StatusCode == http.StatusOK; served != start {
			t.Errorf("%s: served %v", request, served)
		}
	}
	if calls != 2 {
		t.Fatalf("%d requests reached the vendor, want the two account reads", calls)
	}
}
