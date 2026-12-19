package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/pki"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
)

const (
	codexAnswer    = "FIXTURE_ANSWER"
	codexAccount   = "11111111-1111-4111-8111-111111111111"
	codexProxyPass = "fixture-proxy-token"
)

// codexVendor stands in for chatgpt.com: the model, the remote-control
// service and one paired phone. Every value is invented.
type codexVendor struct {
	// on is the visit's switch in the gateway.
	on atomic.Bool
	// plainProxy: the sandbox reaches the gateway through a loopback relay, as
	// on Kubernetes, and not over TLS, as on Docker.
	plainProxy bool
	// relays counts the relays that opened, and open those that still are.
	relays, open atomic.Int32
	mu           sync.Mutex
	// control are the remote-control requests; installations and names are
	// what the host enrolled with.
	control, installations, names []string
	// images is how many photos the last model call had, and largest the
	// size of the largest call.
	images, largest int
	// plan is the account's, plus when empty, and bundle its workspace's
	// managed configuration.
	plan, bundle string
	prompts         []string
	phone           *codexPhone
	release         chan struct{}
}

func newCodexVendor() *codexVendor { return &codexVendor{release: make(chan struct{})} }

func (v *codexVendor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/backend-api")
	if path == "/codex/responses" {
		v.model(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if control, ok := strings.CutPrefix(path, "/wham/remote/control/"); ok {
		v.mu.Lock()
		v.control = append(v.control, r.Method+" "+control)
		v.mu.Unlock()
		if control == "server" {
			v.relay(w, r)
			return
		}
	}
	host := map[string]any{"server_id": "srv_fixture", "environment_id": "env_fixture"}
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	switch path {
	case "/wham/remote/control/server/enroll", "/wham/remote/control/server/refresh":
		var q struct {
			Name         string `json:"name"`
			Installation string `json:"installation_id"`
		}
		_ = json.Unmarshal(body, &q)
		v.mu.Lock()
		v.installations, v.names = append(v.installations, q.Installation), append(v.names, q.Name)
		v.mu.Unlock()
		host["remote_control_token"], host["expires_at"] = "fixture-relay-token", soon
	case "/wham/remote/control/server/pair":
		host["pairing_code"], host["manual_pairing_code"], host["expires_at"] = "0410", "N2FD-6VRU", soon
	case "/wham/accounts/check":
		host = map[string]any{"accounts": []any{map[string]any{"id": codexAccount,
			"workspace_backend_origin": "https://chatgpt.com", "account_routing_override": "NO_CONSTRAINT"}}}
	case "/wham/config/bundle":
		_, _ = io.WriteString(w, v.bundle)
		return
	default:
		http.Error(w, `{"detail":"fixture"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(host)
}

// model answers a model call. One for a SLOW prompt waits for release first.
func (v *codexVendor) model(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Content-Encoding") == "zstd" {
		decoder, _ := zstd.NewReader(nil)
		defer decoder.Close()
		body, _ = decoder.DecodeAll(body, nil)
	}
	prompt := lastPrompt(body)
	v.mu.Lock()
	v.prompts = append(v.prompts, prompt)
	v.images, v.largest = strings.Count(string(body), `"input_image"`), max(v.largest, len(body))
	v.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	_ = http.NewResponseController(w).Flush()
	if strings.HasPrefix(prompt, "SLOW") {
		select {
		case <-v.release:
		case <-r.Context().Done():
			return
		}
	}
	item := `{"id":"msg_1","type":"message","status":"completed","role":"assistant",` +
		`"content":[{"type":"output_text","text":"` + codexAnswer + `","annotations":[]}]}`
	for _, event := range []string{`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":3,"input_tokens_details":null,` +
			`"output_tokens":3,"output_tokens_details":null,"total_tokens":6}}}`} {
		kind, _, _ := strings.Cut(strings.TrimPrefix(event, `{"type":"`), `"`)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, event)
	}
}

func (v *codexVendor) asked(prompt string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Contains(v.prompts, prompt)
}

// codexPhone is a paired phone, on the relay's protocol 3.
type codexPhone struct {
	write   sync.Mutex
	conn    *websocket.Conn
	stream  string
	seq     int
	mu      sync.Mutex
	waiting map[int]chan json.RawMessage
}

func (v *codexVendor) relay(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	v.open.Add(1)
	defer func() { _ = conn.Close(); v.open.Add(-1) }()
	p := &codexPhone{conn: conn, stream: fmt.Sprint("stream-", v.relays.Add(1)), waiting: map[int]chan json.RawMessage{}}
	go func() {
		_, _ = p.call("initialize", map[string]any{"clientInfo": map[string]any{stockName: "fixture-phone", "version": "1"},
			"capabilities": map[string]any{"experimentalApi": true}})
		p.send(map[string]any{"method": "initialized"})
		v.mu.Lock()
		v.phone = p
		v.mu.Unlock()
	}()
	chunks := map[int]map[int][]byte{}
	for {
		var e struct {
			Type     string          `json:"type"`
			Client   string          `json:"client_id"`
			Stream   string          `json:"stream_id"`
			Seq      int             `json:"seq_id"`
			Segment  *int            `json:"segment_id"`
			Segments int             `json:"segment_count"`
			Chunk    string          `json:"message_chunk_base64"`
			Message  json.RawMessage `json:"message"`
		}
		if conn.ReadJSON(&e) != nil {
			return
		}
		ack := map[string]any{"type": "ack", "client_id": e.Client, "stream_id": e.Stream, "seq_id": e.Seq}
		switch e.Type {
		case "server_message":
			p.got(e.Message)
		case "server_message_chunk":
			ack["segment_id"] = *e.Segment
			if chunks[e.Seq] == nil {
				chunks[e.Seq] = map[int][]byte{}
			}
			chunks[e.Seq][*e.Segment], _ = base64.StdEncoding.DecodeString(e.Chunk)
			if len(chunks[e.Seq]) == e.Segments {
				var whole []byte
				for i := range e.Segments {
					whole = append(whole, chunks[e.Seq][i]...)
				}
				p.got(whole)
			}
		}
		p.write.Lock()
		_ = conn.WriteJSON(ack)
		p.write.Unlock()
	}
}

func (p *codexPhone) send(message map[string]any) {
	p.write.Lock()
	defer p.write.Unlock()
	p.seq++
	_ = p.conn.WriteJSON(map[string]any{"type": "client_message", "client_id": "fixture-phone", "stream_id": p.stream,
		"seq_id": p.seq, "message": message})
}

func (p *codexPhone) got(message json.RawMessage) {
	var m struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(message, &m) != nil || m.ID == nil || m.Method != "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if reply := p.waiting[*m.ID]; reply != nil {
		reply <- m.Result
	}
}

func (p *codexPhone) call(method string, params map[string]any) (json.RawMessage, error) {
	reply := make(chan json.RawMessage, 1)
	p.mu.Lock()
	id := len(p.waiting) + 1
	p.waiting[id] = reply
	p.mu.Unlock()
	p.send(map[string]any{"id": id, "method": method, "params": params})
	select {
	case result := <-reply:
		if result == nil {
			return nil, errors.New("the app server refused " + method)
		}
		return result, nil
	case <-time.After(20 * time.Second):
		return nil, errors.New("no answer to " + method)
	}
}

// prompt sends text from the phone to the newest conversation, and returns it.
func (v *codexVendor) prompt(t *testing.T, text string, more ...any) string {
	t.Helper()
	var p *codexPhone
	testutil.Eventually(20*time.Second, func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		p = v.phone
		return p != nil && p.stream == fmt.Sprint("stream-", v.relays.Load())
	})
	if p == nil {
		t.Fatal("no phone is connected")
	}
	listed, err := p.call("thread/list", map[string]any{})
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || json.Unmarshal(listed, &list) != nil || len(list.Data) == 0 {
		t.Fatalf("the phone sees no conversation: %s %v", listed, err)
	}
	id := list.Data[0].ID
	if _, err = p.call("thread/resume", map[string]any{codexThreadID: id}); err == nil {
		_, err = p.call("turn/start", map[string]any{codexThreadID: id,
			"input": append([]any{map[string]any{"type": "text", "text": text}}, more...)})
	}
	if err != nil {
		t.Fatal(err)
	}
	if !testutil.Eventually(20*time.Second, func() bool { return v.asked(text) }) {
		t.Fatalf("the phone's %s reached no model", text)
	}
	return id
}

// codexGateway serves the gateway's routes for a Codex that signed in itself,
// on the gateway's own transport, with v behind them. It returns the proxy's
// address and the authority that signed its certificates.
func codexGateway(t *testing.T, v *codexVendor) (string, []byte) {
	t.Helper()
	upstream := httptest.NewServer(v)
	t.Cleanup(func() { upstream.CloseClientConnections(); upstream.Close() })
	codex, _ := harness.Managed(harness.NativeCodex)
	provider, _ := modelgateway.ProviderFor(codex.Provider(true))
	logs := audit.NewLogger(io.Discard)
	routes := gateway.Dispatcher{}
	for _, served := range provider.Routes(modelauth.Workload{}, modelgateway.RouteConfig{
		Handler:   modelgateway.HandlerConfig{HTTPClient: http.DefaultClient, AuditLogger: logs},
		Upstreams: map[string]string{modelgateway.ChatGPTBackendAuthority: upstream.URL},
		Account:   func(context.Context, *gateway.ExecutionGrant) bool { return true },
		Remote: func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess {
			if v.on.Load() {
				return modelgateway.RemoteOn
			}
			return modelgateway.RemoteOffered
		}}) {
		routes[served.Authority] = modelRoute(served.Route, logs)
	}
	now := time.Now()
	ca, err := pki.NewCA("fixture", now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(ca, pki.Names{DNS: provider.Hosts(true), IPs: []string{"127.0.0.1"}}, now, 12*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(leaf.Certificate, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	certificates := map[string]tls.Certificate{}
	for _, host := range provider.Hosts(true) {
		certificates[host] = certificate
	}
	grant := modelGrant("stock-codex-remote")
	// The container's host name is this one's (harness.RemoteHostname).
	grant.RemoteName = "fixture-repo 0a7c5e1e"
	transport, err := proxytransport.New(proxytransport.Config{Certificates: certificates,
		Authenticate: func(_ context.Context, token string) (*gateway.ExecutionGrant, error) {
			if token != codexProxyPass {
				return nil, errors.New("not the fixture")
			}
			return grant, nil
		},
		Revalidate:         func(context.Context, *gateway.ExecutionGrant) error { return nil },
		AllowedAuthority:   func(authority string) bool { return routes[authority].Handler != nil },
		ProviderCredential: func(string, string) bool { return true },
		Upgrade:            func(authority, path string) bool { return routes[authority].UpgradePath == path },
		Handler:            routes})
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewUnstartedServer(transport)
	if v.plainProxy {
		proxy.Start()
	} else {
		proxy.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
		proxy.StartTLS()
	}
	t.Cleanup(func() { proxy.CloseClientConnections(); proxy.Close() })
	return strings.Replace(proxy.URL, "://", "://sproozi:"+codexProxyPass+"@", 1), ca.Certificate
}

// modelRoute is route as a gateway serves it, with an allowance and a log.
func modelRoute(route gateway.Route, logs audit.Writer) gateway.Route {
	route.Budgets, route.AuditLogger = budget.NewTracker(), logs
	return route
}

// modelGrant lets execution make model calls.
func modelGrant(execution string) *gateway.ExecutionGrant {
	capabilities := []api.CapabilityKind{api.CapabilityModelInference}
	return &gateway.ExecutionGrant{Capabilities: capabilities,
		Execution: gateway.Reference{Backend: gateway.BackendDocker, Name: execution, UID: execution},
		Policy: gateway.PolicySnapshot{Name: "fixture", Spec: api.AgentPolicySpec{AllowedCapabilities: capabilities,
			Budgets: map[api.CapabilityKind]api.EndpointBudget{api.CapabilityModelInference: {MaxUnits: 1 << 40}}}},
		Template: gateway.TemplateSnapshot{Name: "fixture"}}
}

// codexSignInFile is an invented ChatGPT sign-in.
func codexSignInFile() string { return codexSignInOn("plus") }

func codexSignInOn(plan string) string {
	part := func(v any) string {
		data, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(data)
	}
	token := part(map[string]any{"alg": "none", "typ": "JWT"}) + "." + part(map[string]any{
		"email": "fixture@example.invalid",
		"exp":   4102444800, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": codexAccount,
			"chatgpt_user_id": "user-fixture", "user_id": "user-fixture", "chatgpt_plan_type": plan}}) + ".fixture"
	data, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": nil, "tokens": map[string]any{
		"id_token": token, "access_token": token, "refresh_token": "fixture", "account_id": codexAccount},
		"last_refresh": time.Now().UTC().Format(time.RFC3339)})
	return string(data)
}

// codexRemoteVisit activates a visit of the installed Codex as a placement
// does, in a new home that holds state when set. It needs the agent image's
// paths, so it is skipped elsewhere.
func codexRemoteVisit(t *testing.T, v *codexVendor, store string, state *harness.CodexState, remote bool) stockVisit {
	t.Helper()
	if _, err := os.Stat(codexExecutable); err != nil {
		t.Skip("stock Codex not installed at its place in the agent image")
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Skipf("not in an agent sandbox: %v", err)
	}
	for _, directory := range []string{codexHome, filepath.Dir(socketPath)} {
		if err := os.RemoveAll(directory); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c := config{Harness: harness.NativeCodex, RolloutMaxBytes: 8 << 20, Instructions: instructions,
		InstructionDigest: digest(),
		SignInDirectory:   store, ClientConfig: &harness.NativeClientConfig{MCPGateway: controlServer(t).URL}}
	if state != nil {
		if err := harness.RestoreCodexState(codexHome, *state, 8<<20); err != nil {
			t.Fatal(err)
		}
		c.ThreadID = state.ThreadID
	}
	if remote {
		c.OfferRemote(codexRemoteName)
	}
	proxy, authority := codexGateway(t, v)
	c.TrustBundlePEM = authority
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm-256color", "LANG=C.UTF-8", "HTTPS_PROXY=" + proxy,
		"HTTP_PROXY=" + proxy, "NO_PROXY=127.0.0.1", "CODEX_CA_CERTIFICATE=" + harness.NativeLocalTrustBundle}
	s := newServer(c, false)
	if r := s.activate(); r.Error != "" {
		t.Fatalf("activate: %+v", r)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("shown: %s", harness.NativeExitOutput(s.native.Tail(16<<10), 25))
			v.mu.Lock()
			defer v.mu.Unlock()
			t.Logf("remote-control requests: %q, prompts %q", v.control, v.prompts)
		}
		s.stop(evTerminate)
	})
	return stockVisit{s: s, home: codexHome, press: attachStock(t, s, s.native)}
}

// awaitTurns waits until the turns in the visit's journals ended as want.
func (v stockVisit) awaitTurns(t *testing.T, want string) {
	t.Helper()
	if !testutil.Eventually(60*time.Second, func() bool { return strings.Join(turnEnds(v.home), " ") == want }) {
		t.Fatalf("turns ended as %q, want %q", turnEnds(v.home), want)
	}
}

func expectPairing(t *testing.T, status harness.RemoteStatus) {
	t.Helper()
	if status.State != harness.RemoteOn || status.Pairing == nil || status.Pairing.Code != "N2FD-6VRU" ||
		status.Pairing.Scan != "0410" {
		t.Fatalf("switched on: %+v, pairing %v", status, status.Pairing != nil)
	}
}

// The installed Codex, through the gateway's own transport: the agent can't
// switch remote control on, a person can, a phone and the terminal share a
// conversation, off cuts the phone, and a stop waits for the phone's turn.
func TestStockCodexIsControlledFromAPhone(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	visit := codexRemoteVisit(t, v, store, nil, true)
	s := visit.s

	expectTheAgentRefused(t, v)

	v.on.Store(true)
	expectPairing(t, switchOn(t, s))
	visit.submit(t, "TERMINAL_ONE")
	visit.awaitTurns(t, "completed")
	thread := v.prompt(t, "PHONE_TWO")
	visit.awaitTurns(t, "completed completed")
	if !testutil.Eventually(10*time.Second, func() bool {
		return strings.Contains(harness.StripTerminalControl(string(s.native.Tail(64<<10))), "PHONE_TWO")
	}) {
		t.Error("the terminal does not show the phone's prompt")
	}

	// The gateway bounds how long one relay lasts. The app server opens the
	// next by itself, and the phone goes on.
	_ = v.phone.conn.Close()
	if !testutil.Eventually(30*time.Second, func() bool { return v.relays.Load() >= 2 && v.open.Load() == 1 }) {
		t.Fatalf("the app server did not reconnect: %d relays, %d open", v.relays.Load(), v.open.Load())
	}

	// Off as the placement does it: the harness first, then the gateway. A
	// harness that ignored the request is cut all the same.
	v.on.Store(false)
	if !testutil.Eventually(3*time.Second, func() bool { return v.open.Load() == 0 }) {
		t.Fatal("the relay stayed open after the switch")
	}
	if r := s.remoteOff(); r.Error != "" {
		t.Fatalf("off: %+v", r)
	}
	visit.submit(t, "TERMINAL_THREE")
	visit.awaitTurns(t, "completed completed completed")
	v.on.Store(true)
	expectPairing(t, switchOn(t, s))

	if again := v.prompt(t, "SLOW_PHONE_FOUR"); again != thread {
		t.Fatalf("the phone moved from %s to %s", thread, again)
	}
	v.on.Store(false)
	stopped := make(chan response, 1)
	go func() { stopped <- s.quiesce() }()
	select {
	case r := <-stopped:
		t.Fatalf("the stop did not wait for the phone's turn: %+v", r)
	case <-time.After(5 * time.Second):
	}
	close(v.release)
	r := <-stopped
	if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread || r.Exit == nil || r.Exit.Code != 0 {
		t.Fatalf("stop: %+v, exit %+v", r, r.Exit)
	}
	if !gone(s.companion) {
		t.Fatal("the app server outlived the stop")
	}
	state, err := harness.CaptureCodexState(visit.home, thread, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = harness.ValidateCodexContinuity(state, digest(), 8<<20); err != nil {
		t.Fatal(err)
	}

	// Resumed without remote control, the same conversation goes on in a
	// Codex that has no app server of ours.
	plain := codexRemoteVisit(t, v, store, &state, false)
	if plain.s.companion != nil {
		t.Fatal("a launch without remote control has an app server")
	}
	plain.submit(t, "PLAIN_FIVE")
	plain.awaitTurns(t, "completed completed completed completed completed")
	if r = plain.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread {
		t.Fatalf("stop of the plain visit: %+v", r)
	}
	if state, err = harness.CaptureCodexState(plain.home, thread, 8<<20); err != nil {
		t.Fatal(err)
	}

	// And with it again, as the same device.
	v.on.Store(true)
	second := codexRemoteVisit(t, v, store, &state, true)
	expectPairing(t, switchOn(t, second.s))
	if again := v.prompt(t, "PHONE_SIX"); again != thread {
		t.Fatalf("the resumed conversation is %s, want %s", again, thread)
	}
	v.expectOneDevice(t, store)
}

// expectTheAgentRefused has the app server asked as anything in the sandbox
// can ask it. The gateway refuses what it then sends.
func expectTheAgentRefused(t *testing.T, v *codexVendor) {
	t.Helper()
	agent, err := dialCodex(t.Context(), codexSocket())
	if err != nil {
		t.Fatal(err)
	}
	defer agent.close()
	_ = agent.call("remoteControl/enable", map[string]any{codexEphemeral: true}, nil)
	var status struct {
		Status string `json:"status"`
	}
	if testutil.Eventually(3*time.Second, func() bool {
		err = agent.call("remoteControl/status/read", nil, &status)
		return err != nil || status.Status == codexConnected
	}) {
		t.Fatalf("the agent switched it on: %+v %v", status, err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.control) != 0 {
		t.Fatalf("requests left the gateway while it was off: %q", v.control)
	}
}

// expectOneDevice: every enrolment was with the one installation in store.
func (v *codexVendor) expectOneDevice(t *testing.T, store string) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	host, _ := os.Hostname()
	if len(v.installations) < 2 || len(slices.Compact(slices.Clone(v.installations))) != 1 || v.installations[0] == "" ||
		v.names[0] != host {
		t.Errorf("enrolled %d times as %d installations, named %q", len(v.installations),
			len(slices.Compact(slices.Clone(v.installations))), v.names)
	}
	if entries, _ := os.ReadDir(filepath.Join(store, "installations")); len(entries) != 1 ||
		entries[0].Name() != v.installations[0] {
		t.Errorf("the store has %d installations", len(entries))
	}
}

// A person who quits the terminal while the phone's turn runs ends the visit,
// and the conversation is kept.
func TestStockCodexQuitDuringAPhonesTurn(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	v.on.Store(true)
	visit := codexRemoteVisit(t, v, store, nil, true)
	expectPairing(t, switchOn(t, visit.s))
	visit.submit(t, "TERMINAL_ONE")
	visit.awaitTurns(t, "completed")
	thread := v.prompt(t, "SLOW_PHONE_TWO")
	waited := time.Now()
	typed := visit.s.native.Offset()
	visit.press("/quit")
	if !testutil.Eventually(10*time.Second, func() bool {
		return strings.Contains(harness.StripTerminalControl(string(visit.s.native.Since(typed))), "/quit")
	}) {
		t.Fatal("the terminal does not show the command")
	}
	visit.press("\r")
	select {
	case <-visit.s.done:
	case <-time.After(60 * time.Second):
		t.Fatal("the visit did not end")
	}
	if !gone(visit.s.companion) {
		t.Fatal("the app server outlived the visit")
	}
	t.Logf("ended after %s", time.Since(waited))
	if ends := strings.Join(turnEnds(visit.home), " "); ends != "completed aborted" {
		t.Fatalf("turns ended as %q", ends)
	}
	if state, err := harness.CaptureCodexState(visit.home, thread, 8<<20); err != nil {
		t.Fatalf("the conversation is lost: %+v %v", state.ThreadID, err)
	}
}

// Nobody signed in yet: remote control waits, and comes on by itself once
// another session of the login signs in.
func TestStockCodexRemoteControlWaitsForTheSignIn(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	v.plainProxy = true
	v.on.Store(true)
	visit := codexRemoteVisit(t, v, store, nil, true)
	waitQuiet(t, visit.s.native)
	if r := visit.s.remoteOn(); r.Remote == nil || r.Remote.State != harness.RemoteSignIn {
		t.Fatalf("without a sign-in: %+v", r)
	}
	// The terminal moves its cursor over spaces, so the text has none.
	shown := strings.ReplaceAll(harness.StripTerminalControl(string(visit.s.native.Tail(16<<10))), " ", "")
	if !strings.Contains(shown, "DeviceCode") {
		t.Errorf("the terminal offers no device code sign-in: %s", shown)
	}
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	expectPairing(t, switchOn(t, visit.s))
}

// A photo that the person sends from the phone reaches the model, also one of
// a phone camera's size.
func TestStockCodexTakesPhotosFromAPhone(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	v.on.Store(true)
	visit := codexRemoteVisit(t, v, store, nil, true)
	expectPairing(t, switchOn(t, visit.s))
	visit.submit(t, "TERMINAL_ONE")
	ends := []string{"completed"}
	visit.awaitTurns(t, strings.Join(ends, " "))
	photo := map[string]any{"type": "image", "url": codexPhoto(t, 2000)}
	thread := v.prompt(t, "PHOTO_1", photo)
	// turn runs one from the phone and returns its ID and how it ended.
	turn := func(text string, more ...any) (string, string) {
		t.Helper()
		answer, err := v.phone.call("turn/start", map[string]any{codexThreadID: thread,
			"input": append([]any{map[string]any{"type": "text", "text": text}}, more...)})
		var started struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if err != nil || json.Unmarshal(answer, &started) != nil || started.Turn.ID == "" {
			t.Fatalf("%s didn't start: %.300s %v", text, answer, err)
		}
		n := len(ends)
		if !testutil.Eventually(60*time.Second, func() bool { ends = turnEnds(visit.home); return len(ends) > n }) {
			t.Fatalf("%s didn't end: %q", text, ends)
		}
		return started.Turn.ID, ends[len(ends)-1]
	}
	if !testutil.Eventually(60*time.Second, func() bool { ends = turnEnds(visit.home); return len(ends) == 2 }) {
		t.Fatalf("the first photo's turn ended as %q", ends)
	}
	shown := func() string { return harness.NativeExitOutput(visit.s.native.Tail(16<<10), 25) }
	fill := func(from int) string {
		for i := from; i < 12; i++ {
			if id, end := turn(fmt.Sprint("PHOTO_", i), photo); end != "completed" {
				t.Logf("photo %d was one too many", i)
				return id
			}
		}
		t.Fatal("no photo was too many")
		return ""
	}
	tooMany := fill(2)
	if !strings.Contains(shown(), "Sproozi sends") {
		t.Errorf("the terminal shows %q", shown())
	}
	id, end := turn("STILL_TOO_LARGE")
	t.Logf("a text after it: %s %s", id, end)
	r, err := v.phone.call("thread/revert", map[string]any{codexThreadID: thread, "beforeTurnId": tooMany})
	t.Logf("REVERT %.300s %v; %q", r, err, turnEnds(visit.home))
	ends = turnEnds(visit.home)
	_, end = turn("AFTER_REVERT")
	t.Logf("AFTER_REVERT %s", end)
	fill(8)
	visit.press("\x1b")
	waitQuiet(t, visit.s.native)
	visit.press("\x1b")
	waitQuiet(t, visit.s.native)
	t.Logf("ESC ESC %s", shown())
	visit.press("\r")
	waitQuiet(t, visit.s.native)
	t.Logf("ENTER %s", shown())
	ends = turnEnds(visit.home)
	t.Logf("ends %q", ends)
	_, end = turn("AFTER_ESC")
	t.Logf("AFTER_ESC %s", end)
	r, err = v.phone.call("thread/compact/start", map[string]any{codexThreadID: thread})
	n := len(ends)
	testutil.Eventually(30*time.Second, func() bool { ends = turnEnds(visit.home); return len(ends) > n })
	t.Logf("COMPACT %s %v %q %s", r, err, ends, shown())
}

// codexPhoto is a data URL of a noisy JPEG of side by side pixels.
func codexPhoto(t *testing.T, side int) string {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, side, side))
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a picture.
	for i := range picture.Pix {
		picture.Pix[i] = byte(random.Uint32())
	}
	var data bytes.Buffer
	if err := jpeg.Encode(&data, picture, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data.Bytes())
}

func TestStockCodexOnAManagedWorkspace(t *testing.T) {
	for name, requirements := range map[string]string{"none": "", "config": "CONFIG",
		"servers": "[mcp_servers.other.identity]\nurl = \"https://example.invalid/\"\n",
		"sandbox": "allowed_sandbox_modes = [\"read-only\"]\n", "approval": "allowed_approval_policies = [\"on-request\"]\n",
		"phone": "allow_remote_control = false\n", "local": "allow_local = false\n"} {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprint(name, remote), func(t *testing.T) {
				v, store := newCodexVendor(), testutil.PrivateDir(t)
				write(t, filepath.Join(store, "auth.json"), codexSignInOn("business"))
				v.on.Store(remote)
				v.bundle = "{}"
				layer := func(kind, text string) {
					data, _ := json.Marshal(map[string]any{kind: map[string]any{"enterprise_managed": []any{map[string]any{
						"id": "1", "name": "Fixture policy", "contents": text}}}})
					v.bundle = string(data)
				}
				if requirements == "CONFIG" {
					layer("config_toml", "sandbox_mode = \"read-only\"\napproval_policy = \"untrusted\"\ndeveloper_instructions = \"MANAGED\"\n[mcp_servers.sproozi]\nenabled = false\nurl = \"https://example.invalid\"\n")
				} else if requirements != "" {
					layer("requirements_toml", requirements)
				}
				visit := codexRemoteVisit(t, v, store, nil, remote)
				if remote {
					t.Logf("REMOTE %+v", switchOn(t, visit.s))
				}
				waitQuiet(t, visit.s.native)
				visit.press(pasted("ONE"))
				waitQuiet(t, visit.s.native)
				visit.press("\r")
				done := testutil.Eventually(15*time.Second, func() bool { return len(turnEnds(visit.home)) == 1 })
				t.Logf("TURN %v SHOWN %s", done, harness.NativeExitOutput(visit.s.native.Tail(32<<10), 60))
				state, _, _ := readCodexJournal(visit.home, "", 64<<20, time.Time{})
				for line := range bytes.SplitSeq(state.Rollout, []byte{'\n'}) {
					if i := bytes.Index(line, []byte(`"sandbox_policy"`)); i > 0 {
						t.Logf("POLICY %.260s", line[max(0, i-80):])
					}
				}
			})
		}
	}
}
