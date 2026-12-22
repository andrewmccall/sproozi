package main

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455's handshake.
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	gatewaykubernetes "github.com/andrewmccall/sproozi/internal/gateway/kubernetes"
	"github.com/andrewmccall/sproozi/internal/gateway/routetest"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
)

const (
	chatGPTHost  = "chatgpt.com"
	claudeHost   = "api.anthropic.com"
	relayPath    = "/backend-api/wham/remote/control/server"
	remoteName   = "repository 0a7c5e1e"
	installation = "0b0d5f0e-6f0b-4f3e-9a51-6c1f6f1f7a11"
	// slowSession is a request whose answer the fake vendor never gives.
	slowSession = "GET /v1/code/sessions/cse_slow"
)

// remoteCluster is main's composed gateway with the real authenticator and
// registrations, one active session for each name, and a fake vendor.
type remoteCluster struct {
	kube    client.Client
	store   *registry.Store
	refs    map[string]registry.Reference
	proxy   string
	waiting chan struct{}
	records chan string

	mu      sync.Mutex
	reached []string
}

// Write takes one audit record.
func (c *remoteCluster) Write(p []byte) (int, error) {
	c.records <- string(p)
	return len(p), nil
}

// took returns the paths that reached the vendor since the last call.
func (c *remoteCluster) took() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.reached
	c.reached = nil
	return out
}

func (c *remoteCluster) vendor(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.reached = append(c.reached, r.URL.Path)
	c.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "cse_slow") {
		c.waiting <- struct{}{}
		<-r.Context().Done()
		return
	}
	if r.Header.Get("Upgrade") == "" {
		_, _ = io.WriteString(w, "{}")
		return
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec
	connection, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = connection.Close() }()
	_, _ = fmt.Fprintf(connection, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
	_, _ = io.Copy(connection, buffered)
}

// remoteObjects are the cluster objects of one running session.
func remoteObjects(name string) []client.Object {
	model := api.CapabilityModelInference
	meta := func(kind, namespace string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: kind + name, Namespace: namespace, UID: types.UID(kind + name)}
	}
	policy := &api.AgentPolicy{ObjectMeta: meta("policy-", "runs"), Spec: api.AgentPolicySpec{
		MaxExecutionDuration: metav1.Duration{Duration: time.Hour}, AllowedCapabilities: []api.CapabilityKind{model},
		Budgets: map[api.CapabilityKind]api.EndpointBudget{model: {MaxUnits: 100}}}}
	template := &api.AgentTemplate{ObjectMeta: meta("template-", "runs"), Spec: api.AgentTemplateSpec{
		PolicyRef: api.AgentPolicyReference{Name: policy.Name}, Instructions: "x"}}
	template.Annotations = map[string]string{registry.ManagedTemplateAnnotation: strconv.FormatBool(true)}
	run := &api.AgentRun{ObjectMeta: meta("run-", "runs"), Spec: api.AgentRunSpec{
		TemplateRef: api.AgentTemplateReference{Name: template.Name}, Capabilities: []api.CapabilityKind{model}},
		Status: api.AgentRunStatus{Phase: api.AgentRunPhaseRunning, StartedAt: &metav1.Time{Time: time.Now()},
			Identity: api.AgentRunIdentity{ServiceAccountName: "sa-" + name, SandboxName: "pod-" + name}}}
	pod := &corev1.Pod{ObjectMeta: meta("pod-", "agents"), Spec: corev1.PodSpec{ServiceAccountName: "sa-" + name},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "agent",
			ContainerID: "container://native", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	pod.Labels = map[string]string{"sproozi.com/agentrun-uid": string(run.UID)}
	account := &corev1.ServiceAccount{ObjectMeta: meta("sa-", "agents")}
	account.Labels = map[string]string{"sproozi.com/managed-by": "sproozi-controller", "sproozi.com/agentrun": run.Name,
		"sproozi.com/agentrun-namespace": "runs", "sproozi.com/agentrun-uid": string(run.UID)}
	return []client.Object{policy, template, run, pod, account}
}

func newRemoteCluster(t *testing.T, sessions map[string]harness.NativeKind) *remoteCluster {
	t.Helper()
	c := &remoteCluster{refs: map[string]registry.Reference{},
		waiting: make(chan struct{}, 8), records: make(chan string, 64)}
	var objects []client.Object
	for name := range sessions {
		objects = append(objects, remoteObjects(name)...)
	}
	serial := 0
	c.kube = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.AgentRun{}).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			// Like a real API client: an ended context reads nothing.
			Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, o client.Object,
				opts ...client.GetOption,
			) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return w.Get(ctx, key, o, opts...)
			},
			Create: func(ctx context.Context, w client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				serial++
				o.SetUID(types.UID(fmt.Sprintf("registry-%d", serial)))
				return w.Create(ctx, o, opts...)
			}}).Build()
	var err error
	if c.store, err = registry.NewStore(c.kube, "runs"); err != nil {
		t.Fatal(err)
	}
	ledger := budget.NewMemoryLedger()
	for name, kind := range sessions {
		c.register(t, name, kind)
		account := budget.AccountKey(budget.Account("run-"+name, string(api.CapabilityModelInference)))
		if err := ledger.Initialize(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	c.serve(t, ledger)
	return c
}

func (c *remoteCluster) register(t *testing.T, name string, kind harness.NativeKind) {
	t.Helper()
	record, err := c.store.Create(t.Context(), registry.Registration{Harness: kind, Principal: "operator",
		SessionID: "session-" + name, Epoch: 1, OperationID: "move-" + name,
		NativeUUID:        fmt.Sprintf("12345678-1234-1234-1234-%012d", len(c.refs)),
		InstructionDigest: registry.InstructionsDigest("x"), CheckpointDigest: strings.Repeat("b", 64),
		OriginalDeadline: time.Now().Add(time.Hour), TemplateName: "template-" + name,
		Ceilings:        map[api.CapabilityKind]api.EndpointBudget{api.CapabilityModelInference: {MaxUnits: 2}},
		IntendedRunName: "run-" + name, RemoteName: remoteName})
	if err != nil {
		t.Fatal(err)
	}
	c.refs[name] = record.Reference
	if _, err = c.store.BindRun(t.Context(), record.Reference, "run-"+name); err != nil {
		t.Fatal(err)
	}
	if _, err = c.store.Prepared(t.Context(), record.Reference, "pod-"+name); err != nil {
		t.Fatal(err)
	}
	if _, err = c.store.Activate(t.Context(), record.Reference); err != nil {
		t.Fatal(err)
	}
	c.turn(t, name, true)
}

func (c *remoteCluster) serve(t *testing.T, ledger budget.Ledger) {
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
	tokens := k8sfake.NewClientset()
	tokens.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		name := a.(k8stesting.CreateAction).GetObject().(*authv1.TokenReview).Spec.Token
		return true, &authv1.TokenReview{Status: authv1.TokenReviewStatus{Authenticated: true, User: authv1.UserInfo{
			Username: "system:serviceaccount:agents:sa-" + name, UID: "sa-" + name, Extra: map[string]authv1.ExtraValue{
				"authentication.kubernetes.io/pod-name": {"pod-" + name},
				"authentication.kubernetes.io/pod-uid":  {"pod-" + name}}}}}, nil
	})
	vendor := httptest.NewTLSServer(http.HandlerFunc(c.vendor))
	t.Cleanup(vendor.Close)
	model := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // in-process fake
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", vendor.Listener.Addr().String())
		}}}
	t.Cleanup(model.CloseIdleConnections)
	kubeURL, _ := url.Parse("https://kubernetes.default.svc")
	authenticator := gatewaykubernetes.NewAuthenticator(tokens, "sproozi-gateway", c.kube, "agents").WithWatchCache(c.kube)
	journal := diagnose.NewJournal(audit.NewLogger(c), diagnose.Limits{})
	dispatcher, err := composeGateway(cfg, gatewayDeps{journal: journal, budgets: budget.NewTrackerWithLedger(ledger),
		drain: modelgateway.NewDrain(), upstream: model, model: model, kubeURL: kubeURL, kube: model, mcp: model,
		githubTokens: routetest.TokenProvider{}, chatGPT: routetest.ChatGPTStore{},
		remote: authenticator.Remote, account: authenticator.Account})
	if err != nil {
		t.Fatal(err)
	}
	guard := gateway.NewLeakGuard(dispatcher, nil)
	transport, err := proxytransport.New(proxytransport.Config{Certificates: cfg.certificates,
		Authenticate: authenticator.Authenticate, Revalidate: authenticator.Revalidate, Handler: guard,
		AllowedAuthority: guard.Allows, ProviderCredential: guard.ForwardsCredential, Upgrade: guard.Upgrades,
		AuditLogger: journal, RevocationInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(transport)
	t.Cleanup(server.Close)
	c.proxy = server.Listener.Addr().String()
}

func (c *remoteCluster) turn(t *testing.T, name string, on bool) {
	t.Helper()
	if _, err := c.store.SetRemote(t.Context(), c.refs[name], on); err != nil {
		t.Fatal(err)
	}
}

// send sends a request of the named session through the gateway, with headers
// after its own. The session has a sign-in for each vendor, since the gateway
// refuses one vendor's at another whatever the request is.
func (c *remoteCluster) send(t *testing.T, name, host, request, headers string) (net.Conn, *bufio.Reader) {
	t.Helper()
	plain, err := net.Dial("tcp", c.proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	_ = plain.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = fmt.Fprintf(plain, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\nProxy-Authorization: Basic %s\r\n\r\n",
		host, host, base64.StdEncoding.EncodeToString([]byte("sproozi:"+name)))
	response, err := http.ReadResponse(bufio.NewReader(plain), nil)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT: %v %v", response, err)
	}
	inner := tls.Client(plain, &tls.Config{ServerName: host, InsecureSkipVerify: true}) //nolint:gosec // in-process fake
	_, _ = fmt.Fprintf(inner, "%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer fixture-sign-in-%s-%s\r\n%s\r\n",
		request, host, name, host, headers)
	return inner, bufio.NewReader(inner)
}

func (c *remoteCluster) status(t *testing.T, name, host, request, headers string) int {
	t.Helper()
	_, reader := c.send(t, name, host, request, headers)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode
}

func relayHeaders() string {
	return "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nX-Codex-Server-Id: device\r\nX-Codex-Protocol-Version: 3\r\n" +
		"X-Codex-Installation-Id: " + installation + "\r\nX-Codex-Name: " +
		base64.StdEncoding.EncodeToString([]byte(harness.RemoteHostname(harness.NativeCodex, remoteName))) + "\r\n"
}

// The shared gateway serves every provider, but a session only the remote
// control of the harness it is registered for, whatever sign-in it holds.
func TestRemoteControlIsOnlyTheRegisteredHarnesss(t *testing.T) {
	c := newRemoteCluster(t, map[string]harness.NativeKind{"codex": harness.NativeCodex, "claude": harness.NativeClaude})
	connection, reader := c.send(t, "codex", chatGPTHost, "GET "+relayPath, relayHeaders())
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("Codex's own relay: %v %v", response, err)
	}
	_, _ = io.WriteString(connection, "ping")
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("the relay carried %q, %v", echo, err)
	}
	const claudeSession = "GET /v1/code/sessions/cse_fixture"
	if status := c.status(t, "claude", claudeHost, claudeSession, ""); status != http.StatusOK {
		t.Fatalf("Claude Code's own request: %d", status)
	}
	body := `{"name":"` + harness.RemoteHostname(harness.NativeCodex, remoteName) + `","os":"linux","arch":"aarch64",` +
		`"app_server_version":"0.178.0","installation_id":"` + installation + `"}`
	enrol := fmt.Sprintf("X-Codex-Installation-Id: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		installation, len(body), body)
	if status := c.status(t, "codex", chatGPTHost, "POST "+relayPath+"/enroll", enrol); status != http.StatusOK {
		t.Fatalf("Codex's own enrolment: %d", status)
	}
	if reached := c.took(); len(reached) != 3 {
		t.Fatalf("the sessions' own requests reached the vendor as %q", reached)
	}
	for name, refused := range map[string]func() int{
		"Claude Code opens Codex's relay": func() int {
			return c.status(t, "claude", chatGPTHost, "GET "+relayPath, relayHeaders())
		},
		"Claude Code enrols a Codex device": func() int {
			return c.status(t, "claude", chatGPTHost, "POST "+relayPath+"/enroll", enrol)
		},
		"Codex reads a Claude Code session": func() int { return c.status(t, "codex", claudeHost, claudeSession, "") },
		"Codex opens a Claude Code stream": func() int {
			return c.status(t, "codex", claudeHost, claudeSession+"/worker/events/stream", "")
		},
	} {
		if status, reached := refused(), c.took(); status < http.StatusBadRequest || len(reached) != 0 {
			t.Errorf("%s: answered %d, the vendor got %q", name, status, reached)
		}
	}
}

// A session whose registration names no harness has nobody's remote control.
func TestRemoteControlNeedsARegisteredHarness(t *testing.T) {
	on := func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess { return modelgateway.RemoteOn }
	served := 0
	for _, provider := range modelgateway.Providers() {
		if (len(provider.Remote) != 0 || provider.RemoteRelay != "") != (provider.RemoteHarness != "") {
			t.Errorf("%s: remote control without its harness, or the reverse", provider.Name)
		}
		remote := ownRemote(provider.RemoteHarness, on)
		if access := remote(t.Context(), &gateway.ExecutionGrant{Managed: true}); access != modelgateway.RemoteNone {
			t.Errorf("%s: a session without a harness got %v", provider.Name, access)
		}
		if provider.RemoteHarness == "" {
			continue
		}
		served++
		if remote(t.Context(), &gateway.ExecutionGrant{Harness: provider.RemoteHarness}) != modelgateway.RemoteOn {
			t.Errorf("%s: its own harness is refused", provider.Name)
		}
	}
	if served < 2 {
		t.Errorf("%d providers have remote control", served)
	}
}

// What ended a request that waited for the vendor is recorded: never the
// agent, if the session was stopped or its run cancelled.
func TestRemoteControlRecordsWhatEndedARequest(t *testing.T) {
	const refused, left = `"outcome":"refused_policy"`, `"outcome":"cancelled"`
	for name, test := range map[string]struct {
		outcome string
		end     func(*testing.T, *remoteCluster, net.Conn)
	}{
		"switched off": {refused, func(t *testing.T, c *remoteCluster, _ net.Conn) { c.turn(t, "claude", false) }},
		"session stopped": {refused, func(t *testing.T, c *remoteCluster, _ net.Conn) {
			if _, err := c.store.Stop(t.Context(), c.refs["claude"]); err != nil {
				t.Fatal(err)
			}
		}},
		"run cancelled": {refused, func(t *testing.T, c *remoteCluster, _ net.Conn) {
			var run api.AgentRun
			if err := c.kube.Get(t.Context(), client.ObjectKey{Namespace: "runs", Name: "run-claude"}, &run); err != nil {
				t.Fatal(err)
			}
			run.Spec.Cancel = true
			if err := c.kube.Update(t.Context(), &run); err != nil {
				t.Fatal(err)
			}
		}},
		"agent leaves": {left, func(_ *testing.T, _ *remoteCluster, agent net.Conn) { _ = agent.Close() }},
		"switched off, then the agent leaves": {refused, func(t *testing.T, c *remoteCluster, agent net.Conn) {
			c.turn(t, "claude", false)
			_ = agent.Close()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newRemoteCluster(t, map[string]harness.NativeKind{"claude": harness.NativeClaude})
			agent, _ := c.send(t, "claude", claudeHost, slowSession, "")
			limit := time.After(20 * time.Second)
			select {
			case <-c.waiting:
			case <-limit:
				t.Fatal("the request didn't reach the vendor")
			}
			test.end(t, c, agent)
			select {
			case record := <-c.records:
				if !strings.Contains(record, "cse_slow") || !strings.Contains(record, test.outcome) ||
					test.outcome == refused && strings.Contains(record, "gave up") {
					t.Errorf("recorded %s", record)
				}
			case <-limit:
				t.Fatal("nothing was recorded")
			}
		})
	}
}
