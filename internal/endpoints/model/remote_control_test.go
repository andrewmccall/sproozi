package model_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	remoteSession   = "/v1/code/sessions/cse_01Fixture"
	remoteWorker    = remoteSession + "/worker"
	remoteWorkerJWT = "fixture-worker-token"
	remotePrompt    = "fixture phone prompt"
	remoteUsage     = "/api/oauth/usage"
	remoteFile      = "/api/oauth/files/22222222-2222-4222-8222-222222222222/content"
	remoteKey       = "f675ee30-831a-44a8-9777-ab0029f6b749"
	remoteConfig    = `"config":{"cwd":"/workspace/session/workspace","model":"claude-opus-5-5"}`
	remoteCreate    = `{"title":"fixture 0a7c5e1e","bridge":{},"tags":["remote-control-repl"],"idempotency_key":"` +
		remoteKey + `",` + remoteConfig + `}`
)

// remoteBodies are the bodies that stock Claude Code 2.1.348 was recorded
// sending, each with the request it belongs to.
var remoteBodies = []struct{ request, body string }{
	{"POST /v1/code/sessions", remoteCreate},
	// Repeated so after a 403 or a 409.
	{"POST /v1/code/sessions", strings.Replace(remoteCreate, `"idempotency_key":"`+remoteKey+`",`, "", 1)},
	{"POST " + remoteSession + "/client/presence", `{"client_id":"` + remoteKey + `","connected_at":"2026-12-19T17:16:40.274Z"}`},
	{"POST " + remoteSession + "/client/presence", `{"client_id":"` + remoteKey + `","clear":true}`},
	{"POST " + remoteSession + "/bridge", "{}"},
	{"PUT " + remoteWorker, `{"worker_epoch":1,"worker_status":"running","requires_action_details":null,` +
		`"internal_metadata":{"reply_degraded":false},"external_metadata":{"turn":{"open":{"started_at":1797700571467}}}}`},
	{"PUT " + remoteWorker, `{"worker_epoch":1,"connection_status":"disconnected"}`},
	{"POST " + remoteWorker + "/events", `{"worker_epoch":1,"events":[{"payload":{"type":"user","message":{"role":"user",` +
		`"content":"` + remotePrompt + ` <b>&"}}},{"historical":true,"payload":{"type":"result"}}]}`},
	{"POST " + remoteWorker + "/events/delivery", `{"worker_epoch":1,"updates":[{"event_id":"` + remoteKey +
		`","status":"processed"}]}`},
	{"POST " + remoteWorker + "/heartbeat", `{"session_id":"cse_01Fixture","worker_epoch":1}`},
	// A report with members that a later client may add.
	{"PUT " + remoteWorker, `{"worker_epoch":1,"battery":{"level":3}}`},
	{"POST " + remoteWorker + "/events", `{"worker_epoch":1,"events":[{"payload":{},"priority":2}],"attachments":[]}`},
	{"POST /v1/sessions/session_01Fixture/archive", "{}"},
	{"POST /v1/sessions/session_01Fixture/unarchive", "{}"},
}

func remoteBody(request string) string {
	for _, recorded := range remoteBodies {
		if recorded.request == request {
			return recorded.body
		}
	}
	return ""
}

var remoteRequests = []string{
	"GET /api/oauth/profile", "GET /api/oauth/claude_cli/roles", "POST /v1/code/sessions",
	"GET " + remoteSession, "POST " + remoteSession + "/client/presence",
	"POST " + remoteSession + "/bridge", "GET " + remoteWorker, "PUT " + remoteWorker,
	"GET " + remoteWorker + "/events/stream?from_sequence_num=7", "POST " + remoteWorker + "/events",
	"POST " + remoteWorker + "/events/delivery", "POST " + remoteWorker + "/heartbeat",
	"POST /v1/sessions/session_01Fixture/archive", "POST /v1/sessions/session_01Fixture/unarchive",
	"GET " + remoteFile, "GET " + remoteFile + "?model_copy=inference_highres", "GET " + remoteFile + "?for_container=true",
	"GET /api/oauth/files/file_01Fixture/content", "GET " + remoteUsage, "GET " + remoteUsage + "?at_wall=1&skip_spend=1",
}

// remoteGateway serves the Anthropic model route as the gateway composes it.
// access is the session's, read live; nil is a gateway that offers none.
func remoteGateway(t *testing.T, access func() model.RemoteAccess, auth modelauth.Authenticator, upstream string,
	logs io.Writer,
) *httptest.Server {
	t.Helper()
	return accountGateway(t, access, func() bool { return true }, auth, upstream, logs)
}

// accountGateway is remoteGateway with the account permission read live.
func accountGateway(t *testing.T, access func() model.RemoteAccess, account func() bool, auth modelauth.Authenticator,
	upstream string, logs io.Writer,
) *httptest.Server {
	t.Helper()
	config := model.RouteConfig{
		Account:   func(context.Context, *gateway.ExecutionGrant) bool { return account() },
		Handler:   model.HandlerConfig{HTTPClient: http.DefaultClient, AuditLogger: audit.NewLogger(logs)},
		Upstreams: map[string]string{model.AnthropicAuthority: upstream}}
	if access != nil {
		config.Remote = func(ctx context.Context, grant *gateway.ExecutionGrant) model.RemoteAccess {
			// A cluster's gateway reads it live, which fails once ctx has ended.
			if ctx.Err() != nil || grant.Execution.UID != testExecutionGrant().Execution.UID {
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
		if _, ok := gateway.IdentityFromContext(r.Context()); !ok {
			r = r.WithContext(gateway.WithIdentity(r.Context(), testExecutionGrant()))
		}
		handler.ServeHTTP(w, r)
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
			if name != "gateway-held API key" && strings.Contains(request, remoteUsage) {
				continue // Any session that signs in itself may read it.
			}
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
		response := remoteCall(t, server, request, remoteBody(request))
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode != http.StatusOK || response.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s answered %d", request, response.StatusCode)
		}
	}
	if strings.Join(reached, "\n") != strings.Join(remoteRequests, "\n") {
		t.Fatalf("upstream saw %q", reached)
	}
	for _, request := range []string{
		"DELETE /v1/code/sessions", "GET /v1/code/sessions", "POST /v1/code/sessions?x=1", "DELETE " + remoteSession,
		"POST " + remoteWorker + "/events/stream", "GET /v1/code/sessions/../../api/oauth/profile/worker",
		"POST /v1/code/sessions/cse_01Fixture%2Fbridge",
		"POST /v1/code/sessions/session_01Fixture/bridge", "GET /v1/code/sessions/session_01Fixture",
		"POST " + remoteSession + "/events", "POST /v1/environments/bridge", "GET /v1/code/environments", "POST /v1/code/sessions/other/bridge",
		"GET /v1/sessions/session_01Fixture/unarchive", "POST /v1/sessions/cse_01Fixture/unarchive",
		"POST /v1/sessions/session_01Fixture/unarchive?x=1", "POST /v1/sessions/session_01Fixture",
		"GET /api/oauth/files", "POST " + remoteFile, "DELETE " + remoteFile, "GET " + strings.TrimSuffix(remoteFile, "/content"),
		"GET /api/oauth/files/other/content", "GET /api/oauth/files/file_01/other/content",
		"POST /v1/files", "GET /api/oauth/profile?x=1", "POST /api/event_logging/batch", "GET /v1/sessions",
	} {
		if response := remoteCall(t, server, request, ""); response.StatusCode != http.StatusForbidden {
			t.Errorf("%s answered %d", request, response.StatusCode)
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

// The vendor serves more on the same paths than remote control uses, such as
// starting work in an environment on another of the person's machines. Only
// the recorded bodies pass there. What the harness reports about its own
// session passes with members nobody has seen yet.
func TestRemoteControlSendsOnlyTheRecordedBodies(t *testing.T) {
	var sent []byte
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls++
		sent, _ = io.ReadAll(r.Body)
	}))
	defer upstream.Close()
	var logs bytes.Buffer
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, &logs)
	for _, recorded := range remoteBodies {
		response := remoteCall(t, server, recorded.request, recorded.body)
		var want, got any
		_ = json.Unmarshal([]byte(recorded.body), &want)
		if err := json.Unmarshal(sent, &got); err != nil || response.StatusCode != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Errorf("%s answered %d and sent %s, want %s", recorded.request, response.StatusCode, sent, recorded.body)
		}
	}
	served := calls
	with := func(body, member string) string { return strings.TrimSuffix(body, "}") + "," + member + "}" }
	create, worker := "POST /v1/code/sessions", "PUT "+remoteWorker
	for name, strange := range map[string]struct{ request, body string }{
		"an environment":              {create, with(remoteCreate, `"environment_id":"env_01Other"`)},
		"a bridge to an environment":  {create, strings.Replace(remoteCreate, `"bridge":{}`, `"bridge":{"environment_id":"env_01Other"}`, 1)},
		"events":                      {create, with(remoteCreate, `"events":[{"type":"user"}]`)},
		"a first prompt":              {create, with(remoteCreate, `"initial_message":"`+remotePrompt+`"`)},
		"a prompt in its settings":    {create, strings.Replace(remoteCreate, `"config":{`, `"config":{"prompt":"x",`, 1)},
		"a member twice":              {create, with(remoteCreate, `"title":"again"`)},
		"a setting twice":             {create, strings.Replace(remoteCreate, `"config":{`, `"config":{"cwd":"/other",`, 1)},
		"an escaped member twice":     {create, with(remoteCreate, `"\u0074itle":"again"`)},
		"another case":                {create, with(remoteCreate, `"Title":"again"`)},
		"other tags":                  {create, strings.Replace(remoteCreate, "remote-control-repl", "teleport", 1)},
		"a missing member":            {create, strings.Replace(remoteCreate, `"bridge":{},`, "", 1)},
		"a long title":                {create, strings.Replace(remoteCreate, "fixture 0a7c5e1e", strings.Repeat("x", 513), 1)},
		"a title of two lines":        {create, strings.Replace(remoteCreate, "fixture 0a7c5e1e", `x\ny`, 1)},
		"a null title":                {create, strings.Replace(remoteCreate, `"fixture 0a7c5e1e"`, "null", 1)},
		"a second value":              {create, remoteCreate + remoteCreate},
		"a list":                      {create, "[" + remoteCreate + "]"},
		"nothing":                     {create, ""},
		"an unfinished body":          {create, strings.TrimSuffix(remoteCreate, "}")},
		"a bridge with a body":        {"POST " + remoteSession + "/bridge", `{"environment_id":"env_01Other"}`},
		"unarchive with a title":      {"POST /v1/sessions/session_01Fixture/unarchive", `{"title":"x"}`},
		"unarchive without a body":    {"POST /v1/sessions/session_01Fixture/unarchive", ""},
		"a report for an environment": {worker, `{"worker_epoch":1,"environment_id":"env_01Other"}`},
		"a report that isn't whole":   {worker, `{"worker_epoch":1`},
		"a report with more after it": {worker, `{"worker_epoch":1}{}`},
		"events for another session":  {"POST " + remoteWorker + "/events", `{"worker_epoch":1,"events":[],"session_id":"cse_01Other"}`},
		"a session named twice":       {"POST " + remoteWorker + "/heartbeat", `{"session_id":"cse_01Other","session_id":"cse_01Fixture"}`},
		"another session's beat":      {"POST " + remoteWorker + "/heartbeat", `{"session_id":"cse_01Other","worker_epoch":1}`},
	} {
		response := remoteCall(t, server, strange.request, strange.body)
		said, _ := io.ReadAll(response.Body)
		if response.StatusCode != harness.RemoteUnknownStatus || !strings.Contains(string(said), "update Sproozi") {
			t.Errorf("%s answered %d %s", name, response.StatusCode, said)
		}
	}
	if calls != served {
		t.Errorf("%d strange requests reached the vendor", calls-served)
	}
	if strings.Contains(logs.String(), "env_01Other") || strings.Contains(logs.String(), remotePrompt) {
		t.Error("the audit stream holds a body")
	}
}

// The harness opens its event stream again after the last event it had. It
// says so twice, and the vendor hears it once checked.
func TestRemoteControlStreamTakesOnlyItsOwnQuery(t *testing.T) {
	var query, header string
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls++
		query, header = r.URL.RawQuery, r.Header.Get("Last-Event-ID")
	}))
	defer upstream.Close()
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	open := func(asked, last string) int {
		r, err := http.NewRequest(http.MethodGet, server.URL+remoteWorker+"/events/stream"+asked, nil)
		if err != nil {
			t.Fatal(err)
		}
		if last != "" {
			r.Header.Set("Last-Event-ID", last)
		}
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	const capabilities = "worker_capabilities=voicebox-attested%2F1%2Cvoicebox-attested-question%2F1"
	for asked, want := range map[string]string{"": "", "?" + capabilities: "", "?from_sequence_num=41&" + capabilities: "41"} {
		// A header that disagrees with the query is not sent.
		if code := open(asked, "7"); code != http.StatusOK || "?"+query != asked && query != asked || header != want {
			t.Errorf("%q answered %d and sent %q after %q", asked, code, query, header)
		}
	}
	served := calls
	for _, asked := range []string{"?from_sequence_num=0", "?from_sequence_num=-1", "?from_sequence_num=41&from_sequence_num=1",
		"?from=1", "?worker_capabilities=", "?worker_capabilities=a%0Ab", "?session_id=cse_01Other", "?a;b", "?x"} {
		if code := open(asked, ""); code != harness.RemoteUnknownStatus {
			t.Errorf("%q answered %d", asked, code)
		}
	}
	if calls != served {
		t.Errorf("%d strange queries reached the vendor", calls-served)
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
		start := request == "GET /api/oauth/profile" || request == "GET /api/oauth/claude_cli/roles" ||
			strings.Contains(request, remoteUsage)
		if served := remoteCall(t, server, request, "").StatusCode == http.StatusOK; served != start {
			t.Errorf("%s: served %v", request, served)
		}
	}
	if calls != 4 {
		t.Fatalf("%d requests reached the vendor, want the account reads and the usage", calls)
	}
}

// What the person keeps in their account needs the account permission as
// well as whatever else the request needs.
func TestAccountRequestsNeedTheSetting(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer upstream.Close()
	routes := []model.RemoteRoute{
		{Path: regexp.MustCompile(`^/kept$`), Methods: []string{http.MethodGet}, Account: true},
		{Path: regexp.MustCompile(`^/always$`), Methods: []string{http.MethodGet}, Account: true, Ordinary: true}}
	allow := func(v bool) func(context.Context, *gateway.ExecutionGrant) bool {
		return func(context.Context, *gateway.ExecutionGrant) bool { return v }
	}
	for name, c := range map[string]struct {
		account          func(context.Context, *gateway.ExecutionGrant) bool
		access           model.RemoteAccess
		want, ordinarily int
	}{
		"allowed":                {allow(true), model.RemoteOn, 200, 200},
		"turned off":             {allow(false), model.RemoteOn, 403, 403},
		"no setting":             {nil, model.RemoteOn, 403, 403},
		"without remote control": {allow(true), model.RemoteNone, 403, 200},
	} {
		h := &model.RemoteControl{Routes: routes, Account: c.account, HTTPClient: http.DefaultClient, UpstreamURL: upstream.URL,
			Access: func(context.Context, *gateway.ExecutionGrant) model.RemoteAccess { return c.access },
			Next:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })}
		for path, want := range map[string]int{"/kept": c.want, "/always": c.ordinarily} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), testExecutionGrant())))
			if w.Code != want {
				t.Errorf("%s: %s answered %d, want %d", name, path, w.Code, want)
			}
		}
	}
	if calls != 3 {
		t.Errorf("%d requests reached the vendor", calls)
	}
}

// An attachment is the person's own file, so the setting decides it as well as
// the switch. An unknown query is refused.
func TestAttachmentsFollowTheSettingAndTheSwitch(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer upstream.Close()
	access, allowed := model.RemoteOn, true
	server := accountGateway(t, func() model.RemoteAccess { return access }, func() bool { return allowed },
		modelauth.Workload{}, upstream.URL, io.Discard)
	answers := func(request string, want int) {
		t.Helper()
		if response := remoteCall(t, server, request, ""); response.StatusCode != want {
			t.Errorf("remote access %v, account permission %v: %s answered %d, want %d", access, allowed, request, response.StatusCode, want)
		}
	}
	answers("GET "+remoteFile, http.StatusOK)
	answers("GET "+remoteFile+"?model_copy=other", harness.RemoteUnknownStatus)
	answers("GET "+remoteFile+"?url=elsewhere", harness.RemoteUnknownStatus)
	answers("GET "+remoteUsage+"?skip_spend=2", harness.RemoteUnknownStatus)
	allowed = false
	answers("GET "+remoteFile, http.StatusForbidden)
	answers("GET "+remoteUsage, http.StatusForbidden)
	answers("GET "+remoteSession, http.StatusOK)
	allowed, access = true, model.RemoteNone
	answers("GET "+remoteFile, http.StatusForbidden)
	answers("GET "+remoteUsage, http.StatusOK)
	answers("POST "+remoteUsage, http.StatusForbidden)
	if calls != 3 {
		t.Errorf("%d requests reached the vendor", calls)
	}
}

// A large attachment passes as it arrives. One over the bound fails, and never
// looks complete. A redirect isn't followed.
func TestAttachmentsAreStreamedAndBounded(t *testing.T) {
	const limit = 32 << 20
	followed := make(chan struct{})
	size, declared := 0, false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This answer may outlast its case, so it keeps the case's own values.
		size, declared := size, declared
		if size < 0 {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		if declared {
			w.Header().Set("Content-Length", strconv.Itoa(size))
		}
		_, _ = w.Write([]byte("first"))
		_ = http.NewResponseController(w).Flush()
		if !declared {
			select {
			case <-followed:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.CopyN(w, zeros{}, int64(size-len("first")))
	}))
	defer upstream.Close()
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	for _, size = range []int{limit, limit + 1} {
		response := remoteCall(t, server, "GET "+remoteFile, "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%d bytes answered %d", size, response.StatusCode)
		}
		first := make([]byte, len("first"))
		if _, err := io.ReadFull(response.Body, first); err != nil {
			t.Fatalf("the first piece waited for the rest: %v", err)
		}
		followed <- struct{}{}
		n, err := io.Copy(io.Discard, response.Body)
		if size == limit && (err != nil || n != int64(limit-len(first))) || size > limit && err == nil {
			t.Errorf("%d bytes: read %d, %v", size, n, err)
		}
	}
	size, declared = limit+1, true
	if response := remoteCall(t, server, "GET "+remoteFile, ""); response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a declared size over the bound answered %d", response.StatusCode)
	}
	size = -1
	if response := remoteCall(t, server, "GET "+remoteFile, ""); response.StatusCode != http.StatusFound || response.Header.Get("Location") != "" {
		t.Errorf("a redirect answered %d to %q", response.StatusCode, response.Header.Get("Location"))
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
