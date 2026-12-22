package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/gateway/routetest"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

const framingRun = "framing-run"

// upstreamRequest is what the fake upstream read off the wire.
type upstreamRequest struct {
	method, path    string
	contentLength   int64
	chunked         bool
	trailer, header http.Header
	body            []byte
}

// recordingUpstream is one TLS server, speaking HTTP/1.1, that every gateway
// client dials whatever the host. It records each request as it arrived and
// answers it as routetest.Client does.
type recordingUpstream struct {
	mu       sync.Mutex
	requests []upstreamRequest
	client   *http.Client
}

func newRecordingUpstream(t *testing.T) *recordingUpstream {
	t.Helper()
	u := &recordingUpstream{}
	answers := routetest.Client(t).Transport
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests = append(u.requests, upstreamRequest{method: r.Method, path: r.URL.Path,
			contentLength: r.ContentLength, chunked: len(r.TransferEncoding) == 1 && r.TransferEncoding[0] == "chunked",
			trailer: r.Trailer, header: r.Header.Clone(), body: body})
		u.mu.Unlock()
		out := r.Clone(r.Context())
		out.RequestURI = ""
		out.URL, _ = url.Parse("https://" + r.Host + r.URL.RequestURI())
		out.Body = io.NopCloser(bytes.NewReader(body))
		response, err := answers.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		maps.Copy(w.Header(), response.Header)
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	u.client = &http.Client{Transport: &http.Transport{
		DialTLSContext: func(ctx context.Context, _, target string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(target)
			dialer := &tls.Dialer{Config: &tls.Config{ServerName: host,
				InsecureSkipVerify: true, //nolint:gosec // in-process fake
				NextProtos:         []string{"http/1.1"}, MinVersion: tls.VersionTLS12}}
			return dialer.DialContext(ctx, "tcp", address)
		}}}
	return u
}

func (u *recordingUpstream) taken() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.requests
	u.requests = nil
	return out
}

// framingGateway serves main's composed routes behind the inspected transport,
// with every upstream reaching u.
func framingGateway(t *testing.T, u *recordingUpstream) string {
	t.Helper()
	validGatewayEnvironment(t)
	t.Setenv("EGRESS_PROFILES_PATH", egressProfiles(t))
	t.Setenv(modelAuthModeEnv, modelauth.WorkloadMode)
	t.Setenv(openAIKeyEnv, "")
	t.Setenv(copilotTokenEnv, "")
	cfg, err := loadStartupConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.mcpRegistry = routetest.MCPRegistry(t)
	kubeURL, _ := url.Parse("https://kubernetes.default.svc")
	journal := diagnose.NewJournal(&routetest.Recorder{}, diagnose.Limits{})
	dispatcher, err := composeGateway(cfg, gatewayDeps{journal: journal,
		budgets: budget.NewTracker(), upstream: u.client, model: u.client, kubeURL: kubeURL, kube: u.client,
		githubTokens: routetest.TokenProvider{}, chatGPT: routetest.ChatGPTStore{}, mcp: u.client})
	if err != nil {
		t.Fatal(err)
	}
	grant := routetest.Grant(framingRun, "", "")
	grant.Policy.Spec.GitHubPullRequest.AllowedBaseBranches = []string{"main"}
	guard := gateway.NewLeakGuard(dispatcher, nil)
	transport, err := proxytransport.New(proxytransport.Config{Certificates: cfg.certificates,
		Authenticate: func(context.Context, string) (*gateway.ExecutionGrant, error) { return grant.Clone(), nil },
		Revalidate:   func(context.Context, *gateway.ExecutionGrant) error { return nil },
		Handler:      guard, AllowedAuthority: guard.Allows, ProviderCredential: guard.ForwardsCredential,
		Upgrade: guard.Upgrades})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(transport)
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// sendChunked opens an inspected connection to host through the gateway at
// address and sends one request whose body is chunked, with extra headers.
func sendChunked(t *testing.T, address, host, method, path, headers string, body []byte) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n"+
		"Proxy-Authorization: Bearer token\r\n\r\n", host, host)
	reader := bufio.NewReader(conn)
	connected, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || connected.StatusCode != http.StatusOK || reader.Buffered() != 0 {
		t.Fatalf("CONNECT %s: %v %v", host, connected, err)
	}
	client := tls.Client(conn, &tls.Config{ServerName: host, InsecureSkipVerify: true, //nolint:gosec // in-process fake
		NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12})
	var request bytes.Buffer
	fmt.Fprintf(&request, "%s %s HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n%s\r\n",
		method, path, host, headers)
	for chunk := range slicesOf(body, 7000) {
		fmt.Fprintf(&request, "%x\r\n%s\r\n", len(chunk), chunk)
	}
	request.WriteString("0\r\n\r\n")
	go func() { _, _ = client.Write(request.Bytes()) }()
	response, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("%s %s%s: %v", method, host, path, err)
	}
	reply, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(reply)
}

// slicesOf yields body in pieces of at most n bytes.
func slicesOf(body []byte, n int) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		for len(body) > 0 {
			end := min(n, len(body))
			if !yield(body[:end]) {
				return
			}
			body = body[end:]
		}
	}
}

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func receivePack(ref string, pack []byte) []byte {
	command := strings.Repeat("0", 40) + " " + strings.Repeat("a", 40) + " " + ref + "\x00report-status side-band-64k"
	return append([]byte(pktLine(command)+"0000"), pack...)
}

// modelHeaders carries provider's own credential: the leak guard refuses one
// provider's credential on another provider's routes, so each has its own.
func modelHeaders(provider string) string {
	return "Content-Type: application/json\r\nAuthorization: Bearer " + routetest.ProviderCredential + "-" + provider +
		"\r\nChatGPT-Account-Id: acct\r\nCopilot-Integration-Id: copilot-developer-cli\r\n"
}

var (
	anthropicHeaders = modelHeaders(modelgateway.ProviderAnthropic)
	copilotHeaders   = modelHeaders(modelgateway.ProviderCopilot)
	openAIHeaders    = modelHeaders(modelgateway.ProviderOpenAI)
)

// A client that sends a chunked body reaches every handler family, and each
// upstream request is framed by the gateway's own transport, with no trailer
// of the client's: a streamed body is chunked, and a body a handler rebuilt
// goes with its length, except REST pull request creation, whose rebuilt body
// doUpstream sends chunked whatever the client sent.
func TestChunkedRequestsReachEveryUpstreamFramedByTheGateway(t *testing.T) {
	u := newRecordingUpstream(t)
	address := framingGateway(t, u)
	repository := routetest.Repository
	pack := append([]byte("PACK"), bytes.Repeat([]byte{0x5a}, 2<<20)...) // past git's 1 MiB http.postBuffer
	for _, tc := range []struct {
		name, host, path, headers string
		body                      []byte
		// chunked is the upstream framing; a streamed body arrives byte for byte.
		chunked, streamed bool
	}{
		{"git receive-pack", "github.com", "/" + repository + ".git/git-receive-pack",
			"Content-Type: application/x-git-receive-pack-request\r\n",
			receivePack("refs/heads/sproozi/"+framingRun+"/fix", pack), true, true},
		{"pull request create", "api.github.com", "/repos/" + repository + "/pulls", "Content-Type: application/json\r\n",
			[]byte(`{"title":"t","head":"sproozi/` + framingRun + `/fix","base":"main"}`), true, false},
		{"GraphQL", "api.github.com", "/graphql", "Content-Type: application/json\r\n",
			[]byte(`{"query":"query RepositoryInfo($owner: String!, $name: String!) { repository(owner: $owner, name: $name) ` +
				`{ id name owner { login } defaultBranchRef { name } } }","variables":{"owner":"owner","name":"repo"}}`),
			false, false},
		{"Anthropic messages", "api.anthropic.com", "/v1/messages", anthropicHeaders,
			[]byte(`{"model":"claude-fixture","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`), false, false},
		{"Copilot", "api.individual.githubcopilot.com", "/chat/completions", copilotHeaders,
			[]byte(`{"model":"gpt-fixture","messages":[{"role":"user","content":"hi"}]}`), false, false},
		{"ChatGPT backend", "chatgpt.com", "/backend-api/codex/responses", openAIHeaders + "Accept: text/event-stream\r\n",
			[]byte(`{"model":"gpt-fixture","stream":true,"store":false}`), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reply := sendChunked(t, address, tc.host, http.MethodPost, tc.path, tc.headers, tc.body)
			received := u.taken()
			if len(received) == 0 {
				t.Fatalf("no upstream request; the gateway answered %d %q", status, reply)
			}
			got := received[0]
			t.Logf("gateway answered %d; upstream got %s %s length=%d chunked=%v trailer=%v body=%d bytes",
				status, got.method, got.path, got.contentLength, got.chunked, got.trailer, len(got.body))
			if got.method != http.MethodPost || got.path != tc.path || len(got.trailer) != 0 || len(got.body) == 0 {
				t.Errorf("upstream got %s %s with trailer %v and %d bytes", got.method, got.path, got.trailer, len(got.body))
			}
			if got.chunked != tc.chunked || (!tc.chunked && got.contentLength != int64(len(got.body))) {
				t.Errorf("upstream framing: length=%d chunked=%v for %d bytes, want chunked=%v",
					got.contentLength, got.chunked, len(got.body), tc.chunked)
			}
			if tc.streamed && !bytes.Equal(got.body, tc.body) {
				t.Errorf("streamed body: %d of %d bytes, not intact", len(got.body), len(tc.body))
			}
		})
	}
}

// A chunked push keeps the run-owned-branch check, and a chunked body past a
// handler's bound is refused before any upstream call.
func TestChunkedRequestsKeepEveryCheckAndBound(t *testing.T) {
	u := newRecordingUpstream(t)
	address := framingGateway(t, u)
	repository := routetest.Repository
	for _, tc := range []struct {
		name, host, path, headers string
		body                      []byte
		status                    int
	}{
		{"push to a branch the run does not own", "github.com", "/" + repository + ".git/git-receive-pack",
			"Content-Type: application/x-git-receive-pack-request\r\n",
			receivePack("refs/heads/main", []byte("PACKopaque")), http.StatusForbidden},
		{"model body past 16 MiB", "api.anthropic.com", "/v1/messages", anthropicHeaders,
			[]byte(`{"model":"claude-fixture","max_tokens":1,"messages":[{"role":"user","content":"` +
				strings.Repeat("a", 16<<20) + `"}]}`), http.StatusRequestEntityTooLarge},
		{"pull request body past 1 MiB", "api.github.com", "/repos/" + repository + "/pulls",
			"Content-Type: application/json\r\n", []byte(`{"title":"` + strings.Repeat("a", 1<<20) +
				`","head":"sproozi/` + framingRun + `/fix","base":"main"}`), http.StatusBadRequest},
		{"MCP body past 64 KiB", defaultHost, "/mcp/" + routetest.MCPServer,
			"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n",
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"` +
				strings.Repeat("a", 64<<10) + `"}}}`), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reply := sendChunked(t, address, tc.host, http.MethodPost, tc.path, tc.headers, tc.body)
			if status != tc.status {
				t.Errorf("status %d %q, want %d", status, reply, tc.status)
			}
			if received := u.taken(); len(received) != 0 {
				t.Errorf("the refused request reached the upstream: %s %s", received[0].method, received[0].path)
			}
		})
	}
}

// Reads send no body upstream, whatever body the workload sent with them.
func TestReadOnlyRoutesSendNoBody(t *testing.T) {
	u := newRecordingUpstream(t)
	address := framingGateway(t, u)
	for _, tc := range []struct{ name, host, path string }{
		{"Kubernetes read", "kubernetes.default.svc", "/api/v1/namespaces/" + routetest.Namespace + "/pods"},
		{"git discovery", "github.com", "/" + routetest.Repository + ".git/info/refs?service=git-upload-pack"},
		{"Copilot account read", "api.github.com", "/copilot_internal/user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reply := sendChunked(t, address, tc.host, http.MethodGet, tc.path, copilotHeaders,
				[]byte("smuggled body"))
			received := u.taken()
			if len(received) == 0 {
				t.Fatalf("no upstream request; the gateway answered %d %q", status, reply)
			}
			if got := received[0]; got.method != http.MethodGet || len(got.body) != 0 || got.chunked || got.contentLength > 0 {
				t.Fatalf("upstream got %s with %d body bytes, length=%d chunked=%v", got.method, len(got.body),
					got.contentLength, got.chunked)
			}
		})
	}
}

// Headers that belong to the client's connection, the standard set and those
// its Connection header names, reach no upstream on any handler family.
func TestHopByHopHeadersReachNoUpstream(t *testing.T) {
	u := newRecordingUpstream(t)
	address := framingGateway(t, u)
	const hop = "Connection: X-Hop, X-Other-Hop\r\nX-Hop: 1\r\nX-Other-Hop: 2\r\nKeep-Alive: timeout=5\r\n" +
		"Te: trailers\r\nProxy-Connection: keep-alive\r\n"
	for _, tc := range []struct{ name, host, method, path, headers string }{
		{"Kubernetes", "kubernetes.default.svc", http.MethodGet, "/api/v1/namespaces/" + routetest.Namespace + "/pods", ""},
		{"git", "github.com", http.MethodGet, "/" + routetest.Repository + ".git/info/refs?service=git-upload-pack", ""},
		{"egress destination", routetest.EgressHost, http.MethodGet, "/package", ""},
		{"OpenAI protocol", "api.openai.com", http.MethodPost, "/v1/responses", openAIHeaders},
		{"ChatGPT backend", "chatgpt.com", http.MethodPost, "/backend-api/codex/responses", openAIHeaders},
		{"Copilot account relay", "api.github.com", http.MethodGet, "/copilot_internal/user", copilotHeaders},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-5.3-codex","stream":true,"store":false,"input":[]}`)
			status, reply := sendChunked(t, address, tc.host, tc.method, tc.path, tc.headers+hop, body)
			received := u.taken()
			if len(received) == 0 {
				t.Fatalf("no upstream request; the gateway answered %d %q", status, reply)
			}
			for _, name := range []string{"Connection", "X-Hop", "X-Other-Hop", "Keep-Alive", "Te", "Proxy-Connection"} {
				if values := received[0].header.Values(name); len(values) != 0 {
					t.Errorf("upstream got %s: %q", name, values)
				}
			}
		})
	}
}
