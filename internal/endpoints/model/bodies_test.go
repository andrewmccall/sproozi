package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// readWhole reads r's body as one under a credential of the gateway.
func readWhole(r *http.Request) ([]byte, error) {
	body, err := readModelBody(r, maxModelBodyBytes, largeBodies)
	if err != nil {
		return nil, err
	}
	return body.data, nil
}

// largeGateway serves both vendors' model calls, under auth, with pool. Its
// provider records the size of what arrives and answers once release closes.
type largeGateway struct {
	*httptest.Server
	pool    *bodyPool
	release chan struct{}
	arrived atomic.Int64
	calls   atomic.Int32
}

func newLargeGateway(t *testing.T, auth modelauth.Authenticator, pool *bodyPool) *largeGateway {
	t.Helper()
	g := &largeGateway{pool: pool, release: make(chan struct{})}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		g.arrived.Store(n)
		g.calls.Add(1)
		<-g.release
		w.Header().Set("Content-Type", jsonMediaType)
		_, _ = io.WriteString(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(provider.Close)
	config := HandlerConfig{UpstreamURL: provider.URL, ProviderAuth: auth, HTTPClient: provider.Client(),
		AuditLogger: audit.NewLogger(io.Discard), bodies: pool}
	openAI, anthropic := NewChatGPTBackendHandler(config), NewAnthropicHandler(config)
	tracker := budget.NewTracker()
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run := r.Header.Get("X-Run")
		grant := &gateway.ExecutionGrant{Execution: gateway.Reference{Backend: gateway.BackendDocker, Name: run, UID: run},
			Capabilities: []api.CapabilityKind{api.CapabilityModelInference},
			Policy: gateway.PolicySnapshot{Name: "p", Spec: api.AgentPolicySpec{
				AllowedCapabilities: []api.CapabilityKind{api.CapabilityModelInference},
				Budgets:             map[api.CapabilityKind]api.EndpointBudget{api.CapabilityModelInference: {MaxUnits: 1 << 40}}}}}
		handler := http.Handler(anthropic)
		if strings.HasPrefix(r.URL.Path, "/backend-api/") {
			handler = openAI
		}
		gateway.Dispatcher{r.Host: {Capability: api.CapabilityModelInference, Handler: handler, Budgets: tracker}}.
			ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), grant)))
	}))
	t.Cleanup(g.Close)
	return g
}

// photo is a request of about size bytes to path, as each client writes one.
func photo(path string, size int) []byte {
	if path == anthropicMessagesPath {
		return []byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64",` +
			`"media_type":"image/png","data":"` + strings.Repeat("A", size) + `"}}]}]}`)
	}
	return []byte(`{"model":"m","store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_image",` +
		`"image_url":"data:image/png;base64,` + strings.Repeat("A", size) + `"}]}]}`)
}

func (g *largeGateway) send(t *testing.T, run, path, encoding string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, g.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer fixture")
	r.Header.Set("X-Run", run)
	r.Header.Set("Content-Encoding", encoding)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Errorf("the harness got no answer: %v", err)
		return 0, ""
	}
	defer func() { _ = response.Body.Close() }()
	said, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(said)
}

// A conversation with photos is larger than a typed one. The harness's own
// sign-in takes it, and one that is too large says what to do.
func TestModelRequestsTakePhotosUnderTheHarnesssOwnSignIn(t *testing.T) {
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	pool := newBodyPool(maxHeldBytes, maxHeldByExecution, time.Second)
	g := newLargeGateway(t, modelauth.Workload{}, pool)
	close(g.release)
	for _, path := range []string{anthropicMessagesPath, chatGPTBackendResponses} {
		for _, size := range []int{900 << 10, 3 << 20, 15 << 20} {
			body := photo(path, size)
			for encoding, sent := range map[string][]byte{"": body, encodingZstd: encoder.EncodeAll(body, nil)} {
				if status, said := g.send(t, "a", path, encoding, sent); status != http.StatusOK || g.arrived.Load() != int64(len(body)) {
					t.Errorf("%s of %d bytes, %q: %d %.200s, the provider got %d", path, size, encoding, status, said, g.arrived.Load())
				}
			}
		}
		served := g.calls.Load()
		body := photo(path, maxOwnBodyBytes)
		for encoding, sent := range map[string][]byte{"": body, encodingZstd: encoder.EncodeAll(body, nil)} {
			status, said := g.send(t, "a", path, encoding, sent)
			var answer struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(said), &answer) != nil || status != http.StatusRequestEntityTooLarge ||
				!strings.HasPrefix(answer.Error.Message, "This conversation is larger than the 16 MiB") {
				t.Errorf("%s over the limit, %q: %d %s", path, encoding, status, said)
			}
		}
		if g.calls.Load() != served {
			t.Errorf("%s over the limit reached the provider", path)
		}
	}
	if pool.held != 0 || len(pool.by) != 0 {
		t.Errorf("%d bytes are still counted for %d executions", pool.held, len(pool.by))
	}
}

// A credential that the gateway holds keeps its smaller limit.
func TestModelRequestsUnderAHeldCredentialStaySmall(t *testing.T) {
	g := newLargeGateway(t, modelauth.AnthropicAPIKey{Key: "fixture"}, newBodyPool(maxHeldBytes, maxHeldByExecution, time.Second))
	close(g.release)
	if status, _ := g.send(t, "a", anthropicMessagesPath, "", photo(anthropicMessagesPath, 900<<10)); status != http.StatusOK {
		t.Errorf("a small request answered %d", status)
	}
	if status, _ := g.send(t, "a", anthropicMessagesPath, "", photo(anthropicMessagesPath, 2<<20)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a large request answered %d", status)
	}
}

// Large requests hold a bounded part of the gateway's memory: no execution
// takes it all, one over the bound is told to try again, and small requests
// go on.
func TestLargeModelRequestsShareBoundedMemory(t *testing.T) {
	// A request counts for twice its limit while it is read and then for its
	// size, so one fits beside no other of its execution and beside five others.
	const size = 3 << 20
	pool := newBodyPool(2*maxOwnBodyBytes+5*size+(1<<20), 2*maxOwnBodyBytes+(1<<20), 100*time.Millisecond)
	g := newLargeGateway(t, modelauth.Workload{}, pool)
	release := sync.OnceFunc(func() { close(g.release) })
	t.Cleanup(release)
	body := photo(anthropicMessagesPath, size)
	answers := make(chan int, 8)
	start := func(run string) {
		before := g.calls.Load()
		go func() { status, _ := g.send(t, run, anthropicMessagesPath, "", body); answers <- status }()
		if !testutil.Eventually(20*time.Second, func() bool { return g.calls.Load() != before }) {
			t.Fatal("a large request didn't reach the provider")
		}
	}
	start("a")
	// A second one of a would pass its own bound; another execution has room.
	status, said := g.send(t, "a", anthropicMessagesPath, "", body)
	if status != http.StatusServiceUnavailable || !strings.Contains(said, "Try again") {
		t.Errorf("a second large request of one execution answered %d %s", status, said)
	}
	for _, run := range []string{"b", "c", "d", "e", "f"} {
		start(run)
	}
	if status, _ = g.send(t, "g", anthropicMessagesPath, "", body); status != http.StatusServiceUnavailable {
		t.Errorf("a large request over the gateway's bound answered %d", status)
	}
	small := g.calls.Load()
	go func() {
		status, _ := g.send(t, "g", anthropicMessagesPath, "", photo(anthropicMessagesPath, 1<<10))
		answers <- status
	}()
	if !testutil.Eventually(20*time.Second, func() bool { return g.calls.Load() != small }) {
		t.Fatal("a small request waited for the large ones")
	}
	release()
	for range 7 {
		if status := <-answers; status != http.StatusOK {
			t.Errorf("a held request answered %d", status)
		}
	}
	if status, _ = g.send(t, "a", anthropicMessagesPath, "", body); status != http.StatusOK {
		t.Errorf("a large request after the others answered %d", status)
	}
}

func TestLargeModelRequestsWaitForRoom(t *testing.T) {
	pool := newBodyPool(10, 10, 5*time.Second)
	if err := pool.take(t.Context(), "a", 8); err != nil {
		t.Fatal(err)
	}
	taken := make(chan error, 1)
	go func() { taken <- pool.take(t.Context(), "b", 8) }()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := pool.take(ended, "c", 8); !errors.Is(err, context.Canceled) {
		t.Errorf("a request that its harness left answered %v", err)
	}
	pool.give("a", 8)
	if err := <-taken; err != nil {
		t.Errorf("a waiting request answered %v", err)
	}
}

// What a harness reports for remote control counts with the photos: one
// execution can't fill the gateway's memory with uploads that it never ends.
func TestRemoteUploadsShareTheBoundedMemory(t *testing.T) {
	pool := newBodyPool(8*maxRemoteBytes, 4*maxRemoteBytes, 100*time.Millisecond)
	arrived, release := make(chan struct{}, 8), make(chan struct{})
	// An upload that gets past a broken bound would otherwise wait for ever.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	wait := func(signal <-chan struct{}) {
		select {
		case <-signal:
		case <-ctx.Done():
		}
	}
	vendor := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		wait(release)
	}))
	defer vendor.Close()
	handler := &RemoteControl{Routes: claudeRemoteRoutes, UpstreamURL: vendor.URL, HTTPClient: vendor.Client(), bodies: pool,
		Access: func(context.Context, *gateway.ExecutionGrant) RemoteAccess { return RemoteOn }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant := &gateway.ExecutionGrant{Execution: gateway.Reference{UID: "run"}}
		handler.ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), grant)))
	}))
	defer server.Close()
	defer cancel()
	upload := func(body io.Reader) (*http.Response, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/code/sessions/cse_01Fixture/worker/events", body)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer fixture")
		return http.DefaultClient.Do(r)
	}
	// Two that have begun hold all of the execution's share.
	answers := make(chan int, 2)
	var begun []*io.PipeWriter
	for range 2 {
		body, writer := io.Pipe()
		begun = append(begun, writer)
		go func() {
			response, err := upload(body)
			if err != nil {
				answers <- 0
				return
			}
			_ = response.Body.Close()
			answers <- response.StatusCode
		}()
		_, _ = io.WriteString(writer, `{"a":"`+strings.Repeat("a", 2*maxModelBodyBytes))
	}
	held := func(want int64) bool {
		return testutil.Eventually(10*time.Second, func() bool {
			pool.mu.Lock()
			defer pool.mu.Unlock()
			return pool.held == want
		})
	}
	if !held(4 * maxRemoteBytes) {
		t.Fatal("unfinished uploads are not counted")
	}
	response, err := upload(strings.NewReader(`{"a":"` + strings.Repeat("a", 2*maxModelBodyBytes) + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Errorf("a third upload answered %d", response.StatusCode)
	}
	// An ordinary report needs no room.
	go func() {
		wait(arrived)
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
		}
	}()
	if response, err = upload(strings.NewReader(`{"worker_epoch":1}`)); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("a small report: %v, %v", response, err)
	}
	_ = response.Body.Close()
	for _, writer := range begun {
		_, _ = io.WriteString(writer, `"}`)
		_ = writer.Close()
		wait(arrived)
	}
	close(release)
	for range begun {
		if code := <-answers; code != http.StatusOK {
			t.Errorf("an upload that had room answered %d", code)
		}
	}
	if !held(0) {
		t.Error("uploads still count after their end")
	}
}
