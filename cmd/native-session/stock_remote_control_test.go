package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/pki"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
)

const (
	// vendorUser is the type and role of a prompt from the phone.
	vendorUser    = "user"
	vendorSession = "01StockRemoteFixture"
	vendorAccount = "22222222-2222-4222-8222-222222222222"
	// vendorWithheld is in the client's notice instead of earlier messages.
	vendorWithheld = "may be from a different account or organization"
	vendorLink     = "https://claude.ai/code/session_" + vendorSession
	// vendorToken is an invented sign-in; it reaches only vendorFixture.
	vendorToken = "sk-ant-oat01-fixture"
	vendorName  = "fixture-repository 0a7c5e1e"
	phonePrompt = "PHONE_PROMPT say hello"
	draftPrompt = "DRAFT_PROMPT half typed"
	slowPrompt  = "SLOW_PROMPT take your time"
)

// vendorFixture stands in for Anthropic's API, sign-in and remote control.
// Requests reach it through the gateway's own routes for a forwarded sign-in.
type vendorFixture struct {
	mu sync.Mutex
	// titles are the names remote sessions were created with, prompts the
	// last user text of each model call with tools, and other the requests
	// the gateway or fixture refused.
	titles, prompts, other []string
	// refuse answers the creation of a remote session with 403.
	refuse atomic.Bool
	// on is the visit's switch in the gateway.
	on atomic.Bool
	// streams counts the streams that opened; events feeds the open one.
	streams atomic.Int32
	events  chan string
	release chan struct{}
	// account is who is signed in, organization their organisation.
	account, organization string
	// sent holds the remote session's prompts from the phone. A client that
	// opens a stream gets those it hasn't reported as processed, or with
	// replaysAll every one.
	sent       []phoneEvent
	replaysAll bool
	// gone refuses to open the remote session again.
	gone bool
	// continued counts the requests to open the remote session again, and
	// told holds the events that the client sent the vendor.
	continued int
	told      []string
	// silent leaves the request for the account's profile without an answer.
	silent atomic.Bool
	// changed is a client that names an environment as it creates a remote
	// session, which the gateway doesn't know it to do.
	changed atomic.Bool
	// cut ends the open event stream. opened holds each stream's query, and
	// linked counts model calls that mention a remote session's link.
	cut    chan struct{}
	opened []string
	linked atomic.Int32
	// login is the next visit's login sync; nil starts it without a store.
	login *loginSync
	// sizes are the sizes of the model calls.
	sizes []int
	// profile, when set, holds back who is signed in until it closes.
	profile chan struct{}
	// noAccount denies the account permission.
	noAccount atomic.Bool
	// unoffered is a visit that can't have remote control.
	unoffered bool
	// key is a visit on a key that the gateway holds, with no sign-in.
	key bool
	// tools, when set, answers the model calls.
	tools *toolModel
	// usage are the queries of the usage requests that arrived.
	usage []string
}

type phoneEvent struct {
	id, data  string
	processed bool
}

// processed reports that the client has reported every prompt as processed.
func (v *vendorFixture) processed() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return !slices.ContainsFunc(v.sent, func(e phoneEvent) bool { return !e.processed })
}

// delivered takes the client's reports of what became of the phone's prompts.
func (v *vendorFixture) delivered(body []byte) {
	var q struct {
		Updates []struct {
			Event  string `json:"event_id"`
			Status string `json:"status"`
		} `json:"updates"`
	}
	_ = json.Unmarshal(body, &q)
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, update := range q.Updates {
		for i := range v.sent {
			if v.sent[i].id == update.Event && update.Status == "processed" {
				v.sent[i].processed = true
			}
		}
	}
}

func (v *vendorFixture) note(list *[]string, text string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	*list = append(*list, text)
}

func (v *vendorFixture) asked(prompt string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, p := range v.prompts {
		if strings.Contains(p, prompt) {
			n++
		}
	}
	return n
}

// phone sends text as the vendor's app does. Without a platform Claude Code
// takes it for another session's message and asks before it reads it.
func (v *vendorFixture) phone(text string) { v.phoneSends(text, nil) }

// phoneSends sends a prompt of this content, with more of the app's members.
func (v *vendorFixture) phoneSends(content any, more map[string]any) {
	id := fmt.Sprintf("11111111-1111-4111-8111-%012d", time.Now().UnixNano()%1e12)
	payload := map[string]any{"type": vendorUser, "uuid": id, "session_id": "cse_" + vendorSession,
		"client_platform": "ios", "parent_tool_use_id": nil,
		stockMessage: map[string]any{"role": vendorUser, "content": content}}
	maps.Copy(payload, more)
	data, _ := json.Marshal(map[string]any{"event_id": id, "event_type": vendorUser, "sequence_num": time.Now().UnixNano(),
		"source": "client", "client_platform": "ios", "created_at": "2026-12-19T00:00:00Z", "payload": payload})
	event := "event: client_event\nid: 1\ndata: " + string(data) + "\n\n"
	v.mu.Lock()
	v.sent = append(v.sent, phoneEvent{id: id, data: event})
	v.mu.Unlock()
	v.events <- event
}

func (v *vendorFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	answer := func(code int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(value)
	}
	account, organization := v.account, v.organization
	if account == "" {
		account, organization = vendorAccount, "33333333-3333-4333-8333-333333333333"
	}
	path := r.URL.Path
	switch {
	case path == "/v1/messages":
		v.model(w, r, body)
	case path == "/v1/oauth/token":
		answer(200, map[string]any{"access_token": vendorToken, "refresh_token": "sk-ant-ort01-fixture",
			"expires_in": 28800, "scope": strings.Join(vendorScopes, " "), "token_type": "Bearer",
			"account":      map[string]any{"uuid": account, "email_address": "fixture@example.invalid"},
			"organization": map[string]any{"uuid": organization, stockName: "Fixture"}})
	case path == "/api/oauth/profile" && v.silent.Load():
		<-r.Context().Done()
	case path == "/api/oauth/profile":
		if v.profile != nil {
			<-v.profile
		}
		answer(200, map[string]any{
			"account": map[string]any{"uuid": account, "email": "fixture@example.invalid", "full_name": "Fixture",
				"display_name": "Fixture", "has_claude_max": true, "created_at": "2025-01-01T00:00:00Z"},
			"organization": map[string]any{"uuid": organization, stockName: "Fixture", "organization_type": "claude_max",
				"rate_limit_tier": "default_claude_max_5x", "billing_type": "stripe_subscription",
				"subscription_status": "active", "subscription_created_at": "2025-01-01T00:00:00Z"}})
	case path == "/api/oauth/claude_cli/roles":
		answer(200, map[string]any{"organization_role": "admin", "organization_name": "Fixture"})
	case path == "/api/oauth/usage":
		v.note(&v.usage, r.URL.RawQuery)
		window := map[string]any{"utilization": 37, "resets_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		answer(200, map[string]any{"five_hour": window, "seven_day": window})
	case strings.HasPrefix(path, "/api/oauth/files/"):
		data, _ := base64.StdEncoding.DecodeString(vendorPhoto)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	case path == "/v1/code/sessions":
		if v.refuse.Load() {
			answer(403, map[string]any{"error": map[string]any{"type": "permission_error", stockMessage: "fixture"}})
			return
		}
		var q struct {
			Title string `json:"title"`
		}
		_ = json.Unmarshal(body, &q)
		v.note(&v.titles, q.Title)
		v.mu.Lock()
		v.sent = nil
		id := "cse_" + vendorSession
		if len(v.titles) > 1 {
			id += strconv.Itoa(len(v.titles))
		}
		v.mu.Unlock()
		answer(200, map[string]any{"session": map[string]any{"id": id, "status": "active"}})
	case strings.HasSuffix(path, "/bridge"):
		answer(200, map[string]any{"worker_jwt": "eyJGSVhUVVJF.eyJzdWIiOiJmaXh0dXJlIn0.sig", "expires_in": 3600,
			"api_base_url": "https://api.anthropic.com", "worker_epoch": "1"})
	case strings.HasSuffix(path, "/worker/events/stream"):
		v.stream(w, r)
	case strings.HasSuffix(path, "/unarchive"):
		v.mu.Lock()
		v.continued++
		gone := v.gone
		v.mu.Unlock()
		if gone {
			answer(404, map[string]any{"error": map[string]any{"type": "not_found_error", stockMessage: "fixture"}})
			return
		}
		answer(200, map[string]any{})
	case strings.HasSuffix(path, "/worker/events/delivery"):
		v.delivered(body)
		answer(200, map[string]any{})
	case strings.HasSuffix(path, "/worker/events"):
		v.note(&v.told, string(body))
		answer(200, map[string]any{})
	case strings.HasPrefix(path, "/v1/code/sessions/"), strings.HasPrefix(path, "/v1/sessions/"):
		answer(200, map[string]any{"ok": true, "worker": map[string]any{"external_metadata": map[string]any{}},
			"data": []any{}, "session": map[string]any{"id": "cse_" + vendorSession, "status": "active"}})
	default:
		v.note(&v.other, r.Method+" "+path)
		answer(404, map[string]any{"error": map[string]any{"type": "not_found_error", stockMessage: "fixture"}})
	}
}

func (v *vendorFixture) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	control := http.NewResponseController(w)
	v.mu.Lock()
	for i := range v.sent {
		if !v.sent[i].processed || v.replaysAll {
			v.sent[i].processed = false
			_, _ = io.WriteString(w, v.sent[i].data)
		}
	}
	v.mu.Unlock()
	_ = control.Flush()
	v.note(&v.opened, r.URL.RawQuery)
	v.streams.Add(1)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-v.cut:
			return
		case event := <-v.events:
			_, _ = io.WriteString(w, event)
		case <-time.After(2 * time.Second):
			_, _ = io.WriteString(w, ":keepalive\n\n")
		}
		if control.Flush() != nil {
			return
		}
	}
}

// model answers a model call; one for slowPrompt waits for release first.
func (v *vendorFixture) model(w http.ResponseWriter, r *http.Request, body []byte) {
	if v.tools != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		v.tools.answer(w, r)
		return
	}
	var q struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(body, &q)
	if strings.Contains(string(body), "claude.ai/code/session_") {
		v.linked.Add(1)
	}
	if len(q.Tools) != 0 && len(q.Messages) != 0 {
		last := ""
		for _, message := range q.Messages {
			// A system message may follow the prompt.
			if strings.Contains(string(message), `"role":"user"`) {
				last = string(message)
			}
		}
		v.note(&v.prompts, last)
		v.mu.Lock()
		v.sizes = append(v.sizes, len(body))
		v.mu.Unlock()
		if strings.Contains(last, slowPrompt) {
			select {
			case <-v.release:
			case <-r.Context().Done():
				return
			}
		}
	}
	streamMessages(w, r, respond{})
}

// vendorPhoto is a small PNG image.
const vendorPhoto = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

var vendorScopes = []string{"user:inference", "user:profile", "user:sessions:claude_code", "user:mcp_servers",
	"user:file_upload"}

// vendorGateway serves the gateway's routes for a forwarded sign-in over
// CONNECT, as the workload reaches them, with v behind them. It returns the
// proxy's address and the file of the authority that signed its certificate.
func vendorGateway(t *testing.T, v *vendorFixture) (string, string) {
	t.Helper()
	upstream := httptest.NewServer(v)
	t.Cleanup(func() { upstream.CloseClientConnections(); upstream.Close() })
	provider, _ := modelgateway.ProviderFor(modelgateway.ProviderAnthropic)
	grant := modelGrant("stock-remote")
	logs := audit.NewLogger(io.Discard)
	routes := gateway.Dispatcher{}
	relay := provider.SignInRelay(http.DefaultClient, logs)
	relay.UpstreamURL = upstream.URL
	for _, served := range provider.Routes(modelauth.Workload{}, modelgateway.RouteConfig{
		Handler:   modelgateway.HandlerConfig{HTTPClient: http.DefaultClient, AuditLogger: logs},
		Upstreams: map[string]string{modelgateway.AnthropicAuthority: upstream.URL}, SignIn: relay,
		Remote: func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess {
			if v.on.Load() {
				return modelgateway.RemoteOn
			}
			return modelgateway.RemoteOffered
		},
		Account: func(context.Context, *gateway.ExecutionGrant) bool { return !v.noAccount.Load() }}) {
		routes[served.Authority] = modelRoute(served.Route, logs)
	}
	now := time.Now()
	ca, err := pki.NewCA("fixture", now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(ca, pki.Names{DNS: provider.Hosts(true)}, now, 12*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(leaf.Certificate, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(testutil.PrivateDir(t), "ca.pem")
	if err = os.WriteFile(file, ca.Certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	inspect := func(conn net.Conn, authority string) {
		defer func() { _ = conn.Close() }()
		// One connection is served at a time, each request in turn.
		server := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				recorder := &statusWriter{ResponseWriter: w}
				r.Host = authority
				if v.changed.Load() && r.URL.Path == "/v1/code/sessions" {
					body, _ := io.ReadAll(r.Body)
					body = append([]byte(`{"environment_id":"env_01Other",`), body[1:]...)
					r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
				}
				routes.ServeHTTP(recorder, r.WithContext(gateway.WithIdentity(r.Context(), grant)))
				if recorder.status >= 400 {
					v.note(&v.other, fmt.Sprintf("%s %s: %d", r.Method, r.URL.Path, recorder.status))
				}
			})}
		ended := make(chan struct{})
		server.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				close(ended)
			}
		}
		secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
		_ = server.Serve(&oneConnection{conn: secured})
		<-ended
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || routes[r.Host].Handler == nil {
			v.note(&v.other, r.Method+" "+r.Host)
			http.Error(w, "no route", http.StatusForbidden)
			return
		}
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		inspect(&bufferedConnection{Conn: conn, reader: buffered.Reader}, r.Host)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL, file
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type bufferedConnection struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConnection) Read(p []byte) (int, error) { return c.reader.Read(p) }

// oneConnection is a listener with one connection.
type oneConnection struct {
	conn net.Conn
	done bool
}

func (l *oneConnection) Accept() (net.Conn, error) {
	if l.done {
		return nil, io.EOF
	}
	l.done = true
	return l.conn, nil
}
func (l *oneConnection) Close() error   { return nil }
func (l *oneConnection) Addr() net.Addr { return l.conn.LocalAddr() }

// remoteVisit starts the installed Claude Code as the supervisor launches it
// with its own sign-in, through the gateway's routes.
func remoteVisit(t *testing.T, v *vendorFixture, home, thread string, signedIn bool) stockVisit {
	t.Helper()
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("stock Claude Code not installed")
	}
	claudeHome = home
	if signedIn {
		data, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": vendorToken,
			"refreshToken": "sk-ant-ort01-fixture", "expiresAt": time.Now().Add(8 * time.Hour).UnixMilli(),
			"scopes": vendorScopes, "subscriptionType": "max"}})
		if err = os.WriteFile(filepath.Join(home, ".credentials.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	proxy, authority := vendorGateway(t, v)
	c := config{Harness: harness.NativeClaude, RolloutMaxBytes: 8 << 20, ThreadID: thread, Instructions: instructions,
		SignInDirectory: home, ClientConfig: &harness.NativeClientConfig{MCPGateway: controlServer(t).URL}}
	if v.key {
		c.SignInDirectory = ""
	}
	if !v.unoffered {
		c.OfferRemote(vendorName)
	}
	// The hooks of this launch run the image's native-session, which reports
	// to the supervisor's fixed socket.
	s := newServer(c, false)
	if err = os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	if v.login != nil {
		if err = v.login.begin(); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"HOME=" + agentHome, "PATH=" + os.Getenv("PATH"),
		"TERM=xterm-256color", "LANG=C.UTF-8", "HTTPS_PROXY=" + proxy, "NODE_EXTRA_CA_CERTS=" + authority,
		"SSL_CERT_FILE=" + authority}
	if v.key {
		base = append(base, "ANTHROPIC_API_KEY=sproozi-worker-placeholder")
	}
	args, env, err := prepareClaudeLaunch(c, "", base)
	if err != nil {
		t.Fatal(err)
	}
	v.login.settled()
	t.Cleanup(v.login.stop)
	native, err := nativepty.Start(nativepty.Launch{Executable: binary, Args: args, Dir: workspace, Env: env,
		Size: nativepty.Size{Rows: 45, Columns: 150}})
	if err != nil {
		t.Fatal(err)
	}
	s.native = native
	s.apply(change{event: evActivate})
	t.Cleanup(func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		t.Logf("refused: %q", slices.Compact(slices.Sorted(slices.Values(v.other))))
	})
	return stockVisit{s: s, home: home, press: attachStock(t, s, native)}
}

// awaitRemote switches remote control on until it stands at state.
func (v stockVisit) awaitRemote(t *testing.T, state harness.RemoteState) harness.RemoteStatus {
	t.Helper()
	var status harness.RemoteStatus
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("shown: %s", harness.StripTerminalControl(string(v.s.native.Tail(16<<10))))
		}
	})
	if !testutil.Eventually(60*time.Second, func() bool {
		r := v.s.remoteOn()
		if r.Error != "" || r.Remote == nil || r.Remote.Validate(harness.NativeClaude) != nil {
			t.Fatalf("switch on: %+v", r)
		}
		status = *r.Remote
		return status.State == state
	}) {
		t.Fatalf("remote control is %+v, want %s", status, state)
	}
	return status
}

func eventually(t *testing.T, what string, happened func() bool) {
	t.Helper()
	if !testutil.Eventually(60*time.Second, happened) {
		t.Fatalf("%s: never happened", what)
	}
}

func completedTurns(home string) int {
	return strings.Count(stockClient{journal: "projects/*/*.jsonl"}.read(home), `"subtype":"turn_duration"`)
}

// startRemote starts a visit that could be switched on.
func startRemote(t *testing.T, signedIn bool) (*vendorFixture, stockVisit) {
	t.Helper()
	v := &vendorFixture{events: make(chan string, 4), release: make(chan struct{})}
	// A placement switches the gateway on only once the session runs.
	visit := remoteVisit(t, v, testutil.PrivateDir(t), "", signedIn)
	waitQuiet(t, visit.s.native)
	v.on.Store(true)
	return v, visit
}

// stoppedRemote stops a visit and returns the conversation it keeps.
func stoppedRemote(t *testing.T, visit stockVisit) harness.ConversationState {
	t.Helper()
	r := visit.s.quiesce()
	if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID == "" {
		t.Fatalf("stop: %+v", r)
	}
	state, err := harness.CaptureClaudeState(visit.home, workspace, r.ThreadID, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if turn, err := state.FinalTurn(8 << 20); err != nil || turn != r.TurnID {
		t.Fatalf("captured turn %q, %v; the stop reported %q", turn, err, r.TurnID)
	}
	return state
}

// The installed Claude Code connects remote control when the supervisor
// switches it on, without submitting a person's draft or answering a dialog;
// its prompts are ordinary turns, and a stop keeps the conversation.
// conversationBegunFromThePhone: the app can't start another conversation in the
// session, but /clear does, also from there. A stop keeps it like any other.
func conversationBegunFromThePhone(t *testing.T) {
	v, visit := startRemote(t, true)
	visit.submit(t, draftPrompt)
	eventually(t, "the first turn", func() bool { return completedTurns(visit.home) == 1 })
	visit.awaitRemote(t, harness.RemoteOn)
	eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
	before, found, err := visit.s.claudeStatus()
	if err != nil || !found {
		t.Fatalf("status: %v %v", found, err)
	}
	v.phone("/clear")
	eventually(t, "another conversation", func() bool {
		now, found, err := visit.s.claudeStatus()
		return err == nil && found && now.SessionID != before.SessionID
	})
	v.phone(phonePrompt)
	eventually(t, "the phone's turn", func() bool {
		now, found, err := visit.s.claudeStatus()
		return v.asked(phonePrompt) != 0 && err == nil && found && now.Status == claudeStatusIdle
	})
	v.on.Store(false)
	state := stoppedRemote(t, visit)
	if state.Thread() == before.SessionID {
		t.Fatal("the stop kept the conversation before /clear")
	}
	if err = state.ValidateContinuity(8 << 20); err != nil {
		t.Fatal(err)
	}
	next := testutil.PrivateDir(t)
	if err = savedsession.WriteConversation(next, state); err != nil {
		t.Fatal(err)
	}
	resumed := remoteVisit(t, v, next, state.Thread(), true)
	resumed.submit(t, "AFTER_THE_RESUME")
	eventually(t, "a turn after the resume", func() bool { return v.asked("AFTER_THE_RESUME") != 0 })
	if kept := stoppedRemote(t, resumed); kept.Thread() != state.Thread() {
		t.Fatalf("resumed %s as %s", state.Thread(), kept.Thread())
	}
}

func TestStockClaudeRemoteControl(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}
	t.Run("a draft, the phone, off, on and a resume", func(t *testing.T) {
		v, visit := startRemote(t, true)
		visit.press(draftPrompt)
		if status := visit.awaitRemote(t, harness.RemoteOn); status.Link != vendorLink {
			t.Fatalf("link %q", status.Link)
		}
		v.mu.Lock()
		titles, prompts := slices.Clone(v.titles), slices.Clone(v.prompts)
		v.mu.Unlock()
		if !slices.Equal(titles, []string{vendorName}) || len(prompts) != 0 {
			t.Fatalf("created %q; the model was asked %q", titles, prompts)
		}
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		eventually(t, "the draft's turn", func() bool { return completedTurns(visit.home) == 1 })
		if v.asked("") != 1 || v.asked(draftPrompt) != 1 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		v.phone(phonePrompt)
		eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == 2 })
		if v.asked("") != 2 || v.asked(phonePrompt) != 1 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		if v.linked.Load() != 0 {
			t.Fatal("Claude Code is told to write the remote session's link into commits")
		}

		visit.press(draftPrompt)
		if r := visit.s.remoteOff(); r.Error != "" || r.Remote.State != harness.RemoteOff {
			t.Fatalf("off: %+v", r)
		}
		if link := claudeRemoteLink(visit.s.native.PID()); link != "" {
			t.Fatalf("Claude Code still reports %s", link)
		}
		visit.awaitRemote(t, harness.RemoteOn)
		if v.asked("") != 2 {
			t.Fatal("switching off submitted the draft")
		}

		// As a placement stops: the gateway refuses first, then the stop waits.
		v.on.Store(false)
		state := stoppedRemote(t, visit)
		next := testutil.PrivateDir(t)
		if err := savedsession.WriteConversation(next, state); err != nil {
			t.Fatal(err)
		}
		resumed := remoteVisit(t, v, next, state.Thread(), true)
		waitQuiet(t, resumed.s.native)
		v.on.Store(true)
		resumed.awaitRemote(t, harness.RemoteOn)
		v.on.Store(false)
		stoppedRemote(t, resumed)
	})

	t.Run("a half-typed shell command comes back", halfTypedCommandComesBack)

	t.Run("a conversation begun from the phone", conversationBegunFromThePhone)

	t.Run("a dialog is left alone", func(t *testing.T) {
		v, visit := startRemote(t, true)
		visit.press("/config")
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		waitQuiet(t, visit.s.native)
		visit.s.remoteOn()
		if testutil.Eventually(3*remoteKeyWait, func() bool {
			return strings.Contains(shownText(visit.s.native.Tail(64<<10)), claudeRemoteCommand)
		}) {
			t.Fatal("the command was typed into the dialog")
		}
		if status := visit.s.remoteOn().Remote; status.State != harness.RemoteConnecting || len(v.titles) != 0 {
			t.Fatalf("behind a dialog: %+v", status)
		}
		// The first Esc leaves the dialog's search, the second the dialog.
		visit.press("\x1b")
		waitQuiet(t, visit.s.native)
		visit.press("\x1b")
		visit.awaitRemote(t, harness.RemoteOn)
		if len(v.prompts) != 0 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		v.on.Store(false)
		if r := visit.s.quiesce(); r.State != harness.NativeStopped || r.Error != "" || !r.Turnless {
			t.Fatalf("stop without a conversation: %+v", r)
		}
	})

	t.Run("a sign-in inside the session", func(t *testing.T) {
		v, visit := startRemote(t, false)
		visit.awaitRemote(t, harness.RemoteSignIn)
		for _, keys := range []string{"/login", "\r", "\r"} {
			visit.press(keys)
			waitQuiet(t, visit.s.native)
		}
		eventually(t, "the request for a code", func() bool {
			return shows("Paste code here")(visit.s.native.Tail(64 << 10))
		})
		visit.press("fixture-code#fixture-state")
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		eventually(t, "the stored sign-in", claudeSignedIn)
		if status := visit.s.remoteOn().Remote; status.State == harness.RemoteOn {
			t.Fatal("connected behind the sign-in's own dialog")
		}
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		visit.awaitRemote(t, harness.RemoteOn)
		v.on.Store(false)
	})

	t.Run("a stop while the phone's prompt runs", func(t *testing.T) {
		boundQuiesce(t, 6*time.Second)
		v, visit := startRemote(t, true)
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		v.phone(slowPrompt)
		eventually(t, "the phone's prompt", func() bool { return v.asked(slowPrompt) == 1 })
		v.on.Store(false)
		if r := visit.s.quiesce(); r.State != harness.NativeStopping || r.Waiting == "" {
			t.Fatalf("stop during the phone's turn: %+v", r)
		}
		close(v.release)
		eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == 1 })
		stoppedRemote(t, visit)
	})

	t.Run("a vendor that refuses", func(t *testing.T) {
		v, visit := startRemote(t, true)
		v.refuse.Store(true)
		if status := visit.awaitRemote(t, harness.RemoteFailed); status.Reason != harness.RemoteReasonRefused {
			t.Fatalf("refused: %+v", status)
		}
		v.refuse.Store(false)
		visit.awaitRemote(t, harness.RemoteOn)
		v.on.Store(false)
	})

	t.Run("switched off in the gateway", func(t *testing.T) {
		v, visit := startRemote(t, true)
		v.on.Store(false)
		visit.awaitRemote(t, harness.RemoteFailed)
		if len(v.titles) != 0 {
			t.Fatal("a session that is off reached the vendor")
		}
	})
}

// What passes between the client and the vendor: the stream, what a person
// sends from the app, the account reads, and a request nobody recorded.
func TestStockClaudeRemoteControlRequests(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}
	t.Run("a stream that ends and goes on", func(t *testing.T) {
		v, visit := startRemote(t, true)
		v.cut = make(chan struct{})
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the event stream", func() bool { return v.streams.Load() == 1 })
		for i, prompt := range []string{phonePrompt, draftPrompt} {
			v.phone(prompt)
			eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == i+1 })
			v.cut <- struct{}{}
			eventually(t, "the next stream", func() bool { return v.streams.Load() == int32(i+2) })
		}
		if v.asked(phonePrompt) != 1 || v.asked(draftPrompt) != 1 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		if !strings.Contains(v.opened[1], "from_sequence_num=1&") {
			t.Fatalf("the streams were opened with %q: the gateway's check of the cursor may no longer be needed", v.opened)
		}
		v.on.Store(false)
	})

	t.Run("an image from the phone", func(t *testing.T) {
		v, visit := startRemote(t, true)
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		v.phoneSends([]any{map[string]any{"type": "image", "source": map[string]any{"type": "base64",
			"media_type": "image/png", "data": vendorPhoto}}, map[string]any{"type": "text", "text": phonePrompt}}, nil)
		eventually(t, "the image's turn", func() bool { return completedTurns(visit.home) == 1 })
		if v.asked(vendorPhoto) != 1 || v.asked(phonePrompt) != 1 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		eventually(t, "the image in the app's conversation", func() bool {
			v.mu.Lock()
			defer v.mu.Unlock()
			return strings.Contains(strings.Join(v.told, "\n"), vendorPhoto)
		})
		v.on.Store(false)
	})

	// The app can store an attachment apart from its prompt. Where account
	// access is off it doesn't arrive, and the prompt still runs.
	t.Run("a stored attachment from the phone", func(t *testing.T) {
		v, visit := startRemote(t, true)
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		for i, c := range []struct {
			prompt         string
			off            bool
			image, missing int
		}{{phonePrompt, false, 1, 0}, {draftPrompt, true, 1, 1}} {
			v.noAccount.Store(c.off)
			v.phoneSends(c.prompt, map[string]any{"file_attachments": []any{map[string]any{
				// The client doesn't ask twice for the same file.
				"file_uuid": fmt.Sprintf("22222222-2222-4222-8222-22222222222%d", i), "file_name": "photo.png", "is_image": true}}})
			eventually(t, "the attachment's turn", func() bool { return completedTurns(visit.home) == i+1 })
			if v.asked(vendorPhoto) != c.image || v.asked("could not be downloaded") != c.missing || v.asked(c.prompt) != 1 {
				t.Fatalf("account permission denied %v: the model was asked %q", c.off, v.prompts)
			}
		}
		v.on.Store(false)
	})

	// The client keeps an answer for a while, so each case is its own session.
	for name, c := range map[string]struct {
		off   bool
		shown string
		asked int
	}{
		"the plan's usage without remote control":         {false, "37%", 1},
		"the plan's usage without the account permission": {true, "loadusagedata", 0},
	} {
		t.Run(name, func(t *testing.T) {
			v, visit := startRemote(t, true)
			v.noAccount.Store(c.off)
			from := visit.s.native.Offset()
			visit.press("/usage")
			waitQuiet(t, visit.s.native)
			visit.press("\r")
			eventually(t, c.shown, func() bool {
				shown := harness.StripTerminalControl(string(visit.s.native.Since(from)))
				return strings.Contains(strings.Join(strings.Fields(shown), ""), c.shown)
			})
			v.mu.Lock()
			defer v.mu.Unlock()
			if len(v.usage) != c.asked {
				t.Fatalf("the vendor was asked %q", v.usage)
			}
			v.on.Store(false)
		})
	}

	t.Run("a client that has changed", func(t *testing.T) {
		v, visit := startRemote(t, true)
		v.changed.Store(true)
		if status := visit.awaitRemote(t, harness.RemoteFailed); status.Reason != harness.RemoteReasonRequest {
			t.Fatalf("changed: %+v", status)
		}
		if len(v.titles) != 0 {
			t.Fatal("the request reached the vendor")
		}
		v.on.Store(false)
	})
}

// A resumed conversation continues its remote session, which already has the
// earlier messages. One that had none sends them, and one that another account
// resumes sends none of them.
func TestStockClaudeRemoteControlAfterAResume(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}
	resume := func(t *testing.T, v *vendorFixture, state harness.ConversationState) stockVisit {
		t.Helper()
		home := testutil.PrivateDir(t)
		if err := savedsession.WriteConversation(home, state); err != nil {
			t.Fatal(err)
		}
		visit := remoteVisit(t, v, home, state.Thread(), true)
		waitQuiet(t, visit.s.native)
		v.on.Store(true)
		visit.awaitRemote(t, harness.RemoteOn)
		waitQuiet(t, visit.s.native)
		return visit
	}
	told := func(v *vendorFixture) string {
		v.mu.Lock()
		defer v.mu.Unlock()
		return strings.Join(v.told, "\n")
	}
	talk := func(t *testing.T, visit stockVisit) {
		t.Helper()
		visit.press(draftPrompt)
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		eventually(t, "the turn", func() bool { return completedTurns(visit.home) == 1 })
		waitQuiet(t, visit.s.native)
	}

	t.Run("the same account", func(t *testing.T) {
		v, visit := startRemote(t, true)
		talk(t, visit)
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the earlier messages", func() bool { return strings.Contains(told(v), draftPrompt) })
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		v.phone(phonePrompt)
		eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == 2 })
		for _, all := range []bool{false, true} {
			eventually(t, "the report of the phone's prompt", v.processed)
			v.replaysAll = all
			// The gateway refuses first, so the remote session isn't archived.
			v.on.Store(false)
			state := stoppedRemote(t, visit)
			streams := v.streams.Load()
			visit = resume(t, v, state)
			eventually(t, "the next event stream", func() bool { return v.streams.Load() > streams })
			eventually(t, "the next report of the phone's prompt", v.processed)
			waitQuiet(t, visit.s.native)
		}
		if len(v.titles) != 1 || v.continued != 2 {
			t.Fatalf("created %q and continued %d times", v.titles, v.continued)
		}
		if strings.Contains(told(v), vendorWithheld) {
			t.Fatal("the client withheld the earlier messages")
		}
		if v.asked(phonePrompt) != 1 || completedTurns(visit.home) != 2 {
			t.Fatalf("a resume ran the phone's prompt again: %q", v.prompts)
		}
		v.on.Store(false)
	})

	// The stop closes the gateway before the client can report the prompt, so
	// the vendor sends it again. The conversation has it already.
	t.Run("a stop before the phone's prompt is reported", func(t *testing.T) {
		v, visit := startRemote(t, true)
		visit.awaitRemote(t, harness.RemoteOn)
		eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
		v.phone(slowPrompt)
		eventually(t, "the phone's prompt", func() bool { return v.asked(slowPrompt) == 1 })
		v.on.Store(false)
		close(v.release)
		eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == 1 })
		state := stoppedRemote(t, visit)
		if v.processed() {
			t.Fatal("the report passed a closed gateway")
		}
		visit = resume(t, v, state)
		eventually(t, "the report of the phone's prompt", v.processed)
		waitQuiet(t, visit.s.native)
		if v.asked(slowPrompt) != 1 {
			t.Fatal("a resume ran the phone's prompt again")
		}
		v.on.Store(false)
	})

	// The client withholds the earlier messages from a new remote session when
	// the old one is gone. Such a conversation relies on its reports.
	t.Run("a remote session that withholds earlier messages", func(t *testing.T) {
		v, visit := startRemote(t, true)
		talk(t, visit)
		visit.awaitRemote(t, harness.RemoteOn)
		v.on.Store(false)
		v.gone = true
		streams := v.streams.Load()
		visit = resume(t, v, stoppedRemote(t, visit))
		eventually(t, "the notice", func() bool { return strings.Contains(told(v), vendorWithheld) })
		v.gone = false
		eventually(t, "the next event stream", func() bool { return v.streams.Load() > streams })
		v.phone(phonePrompt)
		eventually(t, "the phone's turn", func() bool { return completedTurns(visit.home) == 2 })
		eventually(t, "the report of the phone's prompt", v.processed)
		v.on.Store(false)
		visit = resume(t, v, stoppedRemote(t, visit))
		waitQuiet(t, visit.s.native)
		if v.asked(phonePrompt) != 1 || len(v.titles) != 2 {
			t.Fatalf("created %q; the model was asked %q", v.titles, v.prompts)
		}
		v.on.Store(false)
	})

	for name, other := range map[string]bool{"first switched on after it": false, "another account": true} {
		t.Run(name, func(t *testing.T) {
			v, visit := startRemote(t, true)
			talk(t, visit)
			v.on.Store(false)
			state := stoppedRemote(t, visit)
			if other {
				v.account = "44444444-4444-4444-8444-444444444444"
				v.organization = "55555555-5555-4555-8555-555555555555"
			}
			resume(t, v, state)
			eventually(t, "the client's events", func() bool {
				return strings.Contains(told(v), draftPrompt) || strings.Contains(told(v), vendorWithheld)
			})
			if sent := strings.Contains(told(v), draftPrompt); sent == other {
				t.Fatalf("earlier messages sent: %t", sent)
			}
			v.on.Store(false)
		})
	}
}

// A session that starts with a login stored by another one has the account's
// record too, and connects even while the vendor doesn't answer for the
// profile. With the login alone the client doesn't know its own command.
func TestStockClaudeRemoteControlWithAStoredLogin(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}
	store := testutil.PrivateDir(t)
	start := func(t *testing.T, silent bool) (*vendorFixture, stockVisit) {
		t.Helper()
		v := &vendorFixture{events: make(chan string, 4), release: make(chan struct{})}
		v.silent.Store(silent)
		home := testutil.PrivateDir(t)
		h, _ := harness.Managed(harness.NativeClaude)
		item := h.SignInItems[0]
		v.login = &loginSync{stored: filepath.Join(store, h.SignInFile), native: filepath.Join(home, h.SignInFile),
			items: []*sharedItem{{SignInItem: item, stored: filepath.Join(store, item.Store),
				native: filepath.Join(home, item.File)}},
			quit: make(chan struct{}), stopped: make(chan struct{})}
		// The first session signs in itself; the others get its login.
		_, err := os.Stat(v.login.stored)
		visit := remoteVisit(t, v, home, "", err != nil)
		waitQuiet(t, visit.s.native)
		v.on.Store(true)
		return v, visit
	}
	first, _ := start(t, false)
	account := filepath.Join(store, "account.json")
	eventually(t, "the stored account", func() bool { return strings.Contains(stockFile(account), "accountUuid") })
	t.Logf("stored %s", stockFile(account))
	t.Run("with the record", func(t *testing.T) {
		_, visit := start(t, true)
		visit.awaitRemote(t, harness.RemoteOn)
	})
	t.Run("with the login alone", func(t *testing.T) {
		// The first session still runs, and would store its account again.
		first.login.stop()
		if err := os.Remove(account); err != nil {
			t.Fatal(err)
		}
		_, visit := start(t, true)
		if testutil.Eventually(5*remoteKeyWait, func() bool {
			return visit.s.remoteOn().Remote.State == harness.RemoteOn
		}) {
			t.Fatal("connected without an account: the record may no longer be needed")
		}
	})
}

func stockFile(name string) string {
	data, _ := os.ReadFile(name)
	return string(data)
}

// Claude Code lists its commands as it starts. When its vendor says only
// later who is signed in, remote control still connects, without a prompt to
// the model or a stop of the running turn.
func TestStockClaudeRemoteControlWithASlowVendor(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}

	t.Run("a vendor that is slow to say who is signed in", func(t *testing.T) {
		wait := remoteAccountWait
		remoteAccountWait = 5 * time.Second
		t.Cleanup(func() { remoteAccountWait = wait })
		v := &vendorFixture{events: make(chan string, 4), release: make(chan struct{}), profile: make(chan struct{})}
		v.on.Store(true)
		visit := remoteVisit(t, v, testutil.PrivateDir(t), "", true)
		if status := visit.awaitRemote(t, harness.RemoteFailed); status.Reason != harness.RemoteReasonTimeout {
			t.Errorf("before it said so: %+v", status)
		}
		visit.press(draftPrompt)
		close(v.profile)
		visit.awaitRemote(t, harness.RemoteOn)
		if !shows(claudeReloaded)(visit.s.native.Tail(64 << 10)) {
			t.Error("the client had the command without looking again: this no longer covers a slow vendor")
		}
		if len(v.prompts) != 0 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		visit.press("\r")
		eventually(t, "the draft's turn", func() bool { return completedTurns(visit.home) == 1 })
		if v.asked("") != 1 || v.asked(draftPrompt) != 1 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		v.on.Store(false)
		stoppedRemote(t, visit)
	})

	t.Run("a slow vendor while a turn runs", func(t *testing.T) {
		v := &vendorFixture{events: make(chan string, 4), release: make(chan struct{}), profile: make(chan struct{})}
		v.on.Store(true)
		visit := remoteVisit(t, v, testutil.PrivateDir(t), "", true)
		waitQuiet(t, visit.s.native)
		visit.press(slowPrompt)
		waitQuiet(t, visit.s.native)
		visit.press("\r")
		eventually(t, "the turn", func() bool { return v.asked(slowPrompt) == 1 })
		close(v.profile)
		visit.press(draftPrompt)
		eventually(t, "the command's absence", func() bool {
			visit.s.remoteOn()
			return shows(claudeRemoteUnknown)(visit.s.native.Tail(64 << 10))
		})
		queued := func() bool { return shows(claudeReloadCommand)(visit.s.native.Tail(64 << 10)) }
		if testutil.Eventually(5*time.Second, queued) || completedTurns(visit.home) != 0 {
			t.Error("the running turn was interrupted or a command queued behind it")
		}
		close(v.release)
		eventually(t, "the turn's end", func() bool { return completedTurns(visit.home) == 1 })
		visit.awaitRemote(t, harness.RemoteOn)
		if v.asked("") != 1 || v.asked(draftPrompt) != 0 {
			t.Fatalf("the model was asked %q", v.prompts)
		}
		v.on.Store(false)
		stoppedRemote(t, visit)
	})
}

func halfTypedCommandComesBack(t *testing.T) {
	v, visit := startRemote(t, true)
	visit.press("!echo half")
	waitQuiet(t, visit.s.native)
	back := func(when string, at uint64) {
		t.Helper()
		waitQuiet(t, visit.s.native)
		if !shows("!echo half")(visit.s.native.Since(at)) {
			t.Fatalf("%s left it aside: %s", when, harness.StripTerminalControl(string(visit.s.native.Since(at))))
		}
	}
	at := visit.s.native.Offset()
	visit.awaitRemote(t, harness.RemoteOn)
	back("switching on", at)
	at = visit.s.native.Offset()
	begun := time.Now()
	if r := visit.s.remoteOff(); r.Error != "" || claudeRemoteLink(visit.s.native.PID()) != "" {
		t.Fatalf("off: %+v", r)
	}
	// A placement closes the gateway after two seconds.
	t.Logf("switched off in %s", time.Since(begun))
	back("switching off", at)
	if len(v.prompts) != 0 {
		t.Fatalf("the model was asked %q", v.prompts)
	}
	v.on.Store(false)
}

// Photos of a phone camera's size reach the model. Once there are too many,
// Claude Code leaves the old ones out by itself and goes on.
func TestStockClaudeTakesPhotosFromAPhone(t *testing.T) {
	stockClients(t)
	if _, err := os.Stat("/usr/local/bin/native-session"); err != nil {
		t.Skip("no native-session for the launch's hooks: run in the agent image")
	}
	v, visit := startRemote(t, true)
	visit.awaitRemote(t, harness.RemoteOn)
	eventually(t, "the event stream", func() bool { return v.streams.Load() != 0 })
	_, data, _ := strings.Cut(codexPhoto(t, 2000), ",")
	photo := map[string]any{"type": "image",
		"source": map[string]any{"type": "base64", "media_type": "image/jpeg", "data": data}}
	content := []any{map[string]any{"type": "text", "text": "SEVEN_PHOTOS"}}
	for range 7 {
		content = append(content, photo)
	}
	for turn := 1; turn <= 5; turn++ {
		if turn == 5 {
			content = content[:1]
		}
		v.phoneSends(content, nil)
		eventually(t, fmt.Sprint("turn ", turn), func() bool { return completedTurns(visit.home) == turn && v.processed() })
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if largest, last := slices.Max(v.sizes), v.sizes[len(v.sizes)-1]; largest < 8<<20 || largest > 16<<20 || last > 8<<20 {
		t.Fatalf("the model calls had %v bytes", v.sizes)
	}
}
