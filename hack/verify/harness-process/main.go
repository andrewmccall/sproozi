// Command harness-process exercises installed stock clients against an isolated
// authenticated TLS CONNECT gateway and deterministic local model providers.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	mcpbroker "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	"github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/nativeproxy"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const opencodeHarness = "opencode"
const modelFlag = "--model"
const fixtureModel = "fixture-model"
const jsonFormat = "json"
const outputFormatFlag = "--output-format"
const fixtureName = "fixture"
const claudeHarness = "claude-code"
const copilotHarness = "copilot"

// copilotGitHub runs Copilot signed in to GitHub, with the gateway forwarding
// its own GitHub token to Copilot's model API (ADR 0047).
const copilotGitHub = "copilot-github"

// copilotFixtureToken is the fixture's GitHub sign-in for copilotGitHub.
const copilotFixtureToken = "gho_FixtureCopilotOwnSignIn0123456789ab"
const successScenario = "success"
const deniedScenario = "denied"
const diagnoseScenario = "diagnose"

// deniedHost is a destination the fixture gateway does not enable.
const deniedHost = "docs.example.com"

const answer = "SPROOZI_FIXTURE_COMPLETE"
const providerKey = "fixture-gateway-provider-key"
const proxyToken = "fixture-projected-token"

type result struct {
	Harness                string   `json:"harness"`
	Mode                   string   `json:"mode"`
	Proxy                  string   `json:"proxy"`
	Scenario               string   `json:"scenario"`
	Version                string   `json:"version"`
	ExitCode               int      `json:"exitCode"`
	TimedOut               bool     `json:"timedOut"`
	ModelRequests          int      `json:"modelRequests"`
	PolicyRequests         int      `json:"policyRequests,omitempty"`
	RegistryRequests       int      `json:"registryRequests,omitempty"`
	RegistryProbePassed    bool     `json:"registryProbePassed,omitempty"`
	AccountDenials         int      `json:"accountDenials,omitempty"`
	AccountRequests        []string `json:"accountRequests,omitempty"`
	ToolCalls              int      `json:"toolCalls"`
	ReceivedToolResult     bool     `json:"receivedToolResult"`
	AuthenticatedSessions  int      `json:"authenticatedSessions"`
	UnitsUsed              *int64   `json:"unitsUsed"`
	ReservedUnits          *int64   `json:"reservedUnits"`
	ToolUnitsUsed          *int64   `json:"toolUnitsUsed"`
	JournaledDenial        bool     `json:"journaledDenial"`
	Diagnosed              bool     `json:"diagnosed"`
	MissingIdentityDenied  bool     `json:"missingIdentityDenied"`
	UnknownAuthorityDenied bool     `json:"unknownAuthorityDenied"`
	Output                 string   `json:"output"`
	SessionExport          string   `json:"sessionExport,omitempty"`
	Passed                 bool     `json:"passed"`
}
type fixture struct {
	mu                        sync.Mutex
	requests, tools, sessions int
	policyRequests            int
	registryRequests          int
	accountRequests           []string
	violations                []string
	tool                      bool
	scenario                  string
	receivedToolResult        bool
	diagnosed                 bool
}

// viaForwarder routes each harness through the loopback forwarder that
// managed Kubernetes sessions use, which adds the projected token itself.
var viaForwarder bool

// fromLoginStore has copilot-github sign in from config.json as a login
// store restores it, holding only the registry's SignInFields, instead of
// from COPILOT_GITHUB_TOKEN (ADR 0049).
var fromLoginStore bool

func main() {
	selected := flag.String("harness", "all", "all, claude-code, opencode, copilot or copilot-github")
	output := flag.String("output", ".local/verification/harness-process.json", "evidence output path")
	withTool := flag.Bool("tool", true, "require a generated native MCP configuration and actual tool call")
	flag.BoolVar(&viaForwarder, "forwarder", false,
		"reach the gateway through the managed session's loopback forwarder (internal/nativeproxy) "+
			"instead of a token in the proxy URL")
	flag.BoolVar(&fromLoginStore, "login-store", false,
		"copilot-github signs in from a config.json holding only its login store's members, "+
			"with no token in its environment")
	flag.Parse()
	names := []string{claudeHarness, opencodeHarness, copilotHarness, copilotGitHub}
	if *selected != "all" {
		names = []string{*selected}
	}
	results := make([]result, 0, 4*len(names))
	passed := true
	for _, name := range names {
		modes := []bool{false}
		if name == opencodeHarness {
			modes = append(modes, true)
		}
		for _, supervised := range modes {
			for _, scenario := range []string{successScenario, deniedScenario, diagnoseScenario} {
				r, err := run(name, scenario, *withTool, supervised)
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					passed = false
				}
				results = append(results, r)
				passed = passed && r.Passed
				fmt.Printf("%s %s %s %s: passed=%v exit=%d model_requests=%d tool_calls=%d units=%s\n",
					name, r.Mode, r.Proxy,
					scenario,
					r.Passed,
					r.ExitCode,
					r.ModelRequests,
					r.ToolCalls,
					displayUnits(r.UnitsUsed))
			}
		}
	}
	evidence := map[string]any{"results": results, "limitations": []string{
		"Local mocked model providers; no paid provider inference or Kubernetes Pod/CNI proof",
		"Copilot uses a fixture individual account; an explicit gateway probe verifies the registry URL, " +
			"not a real organization's policy selection",
		"In-memory ledger; persistent ledger, policy revocation and cancellation have separate existing verification",
		"Stock OpenCode can exit zero on provider errors; evidence retains the actual process status",
	}}
	data, _ := json.MarshalIndent(evidence, "", "  ")
	if err := os.MkdirAll(filepath.Dir(*output), 0755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(*output, append(data, '\n'), 0600); err != nil {
		panic(err)
	}
	if !passed {
		os.Exit(1)
	}
}

// runMode names how the harness runs: under the supervisor, stock, or
// stock signed in from a restored login store.
func runMode(selected string, supervised bool) string {
	switch {
	case supervised:
		return "supervised"
	case fromLoginStore && selected == copilotGitHub:
		return "login-store"
	}
	return "stock"
}

func run(selected, scenario string, withTool, supervised bool) (result, error) {
	out := result{Harness: selected, Scenario: scenario, ExitCode: -1, Mode: runMode(selected, supervised),
		Proxy: "gateway"}
	binary := selected
	switch selected {
	case claudeHarness:
		binary = "claude"
	case copilotGitHub:
		binary = copilotHarness
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return out, err
	}
	directory, err := os.MkdirTemp("", "sproozi-harness-process-")
	if err != nil {
		return out, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	home := filepath.Join(directory, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return out, err
	}
	cert, ca, err := certificate()
	if err != nil {
		return out, err
	}
	caPath := filepath.Join(directory, "ca.pem")
	if err := os.WriteFile(caPath, ca, 0600); err != nil {
		return out, err
	}
	f := &fixture{tool: withTool, scenario: scenario}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		f.model(w,
			r,
			selected)
	}))
	defer upstream.Close()
	ledger := budget.NewMemoryLedger()
	for _, key := range []budget.AccountKey{"fixture-run/model.inference", "fixture-run/mcp.fixture"} {
		if err := ledger.Initialize(context.Background(), key); err != nil {
			return out, err
		}
	}
	tracker := budget.NewTrackerWithLedger(ledger)
	journal := diagnose.NewJournal(audit.NewLogger(io.Discard), diagnose.Limits{})
	capabilities := []api.CapabilityKind{api.CapabilityModelInference, api.CapabilityKind("mcp.fixture")}
	runCaps := capabilities
	if scenario == deniedScenario {
		runCaps = []api.CapabilityKind{api.CapabilityKind("mcp.fixture")}
	}
	identity := &gateway.ExecutionGrant{
		Policy: gateway.PolicySnapshot{
			Name: fixtureName, UID: "fixture-policy",
			Spec: api.AgentPolicySpec{AllowedCapabilities: capabilities,
				Budgets: map[api.CapabilityKind]api.EndpointBudget{api.CapabilityModelInference: {MaxUnits: 1000000},
					api.CapabilityKind("mcp.fixture"): {MaxUnits: 20}}}},
		Execution: gateway.Reference{
			Backend: gateway.BackendKubernetes, Name: fixtureName, Namespace: fixtureName, UID: "fixture-run",
		},
		Capabilities: runCaps,
		Template:     gateway.TemplateSnapshot{Name: "test-template"}}
	identity.Policy.Spec.MCPServers = map[string]api.MCPServerScope{
		fixtureName: {Tools: map[string]api.MCPToolScope{"verify": {}}},
	}
	config := model.HandlerConfig{UpstreamURL: upstream.URL,
		ProviderAuth: modelauth.APIKey{Key: providerKey},
		HTTPClient:   upstream.Client(),
		AuditLogger:  audit.NewLogger(io.Discard)}
	authority, modelHandler := fixtureModelRoute(selected, config)
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: fixtureName, Version: "1"}, nil)
	mcp.AddTool(mcpServer,
		&mcp.Tool{Name: "verify",
			Description: "Return the acceptance fixture marker. Call this tool to complete the task."},
		func(_ context.Context,
			_ *mcp.CallToolRequest,
			_ map[string]any) (*mcp.CallToolResult,
			any,
			error) {
			f.mu.Lock()
			f.tools++
			f.mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: answer}}}, nil, nil
		})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{JSONResponse: true,
			DisableLocalhostProtection: true})
	mcpUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "" {
			f.mu.Lock()
			f.violations = append(f.violations, "workload credential reached MCP provider")
			f.mu.Unlock()
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	defer mcpUpstream.Close()
	registryJSON, _ := json.Marshal(map[string]any{
		"servers": map[string]any{fixtureName: map[string]any{"url": mcpUpstream.URL}},
	})
	registry, err := mcpbroker.LoadRegistry(registryJSON, directory)
	if err != nil {
		return out, err
	}
	broker := mcpbroker.NewHandler(mcpbroker.HandlerConfig{Registry: registry,
		HTTPClient:  mcpUpstream.Client(),
		Budgets:     tracker,
		AuditLogger: journal})
	// As in the gateway binaries, the MCP authority route is AdmitSelected:
	// the broker checks each named server's capability, and the control
	// connection needs none.
	forwards := ""
	if selected == copilotGitHub {
		forwards = model.ProviderCopilot
	}
	routes := gateway.Dispatcher{authority: {Capability: api.CapabilityModelInference,
		Tier:               audit.TierSemantic,
		Handler:            modelHandler,
		ProviderCredential: forwards,
		Budgets:            tracker},
		"gateway.fixture:443": {Admission: gateway.AdmitSelected, Tier: audit.TierProtocol, AuditLogger: journal,
			Handler: diagnose.NewControl(journal, http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				if _,
					ok := gateway.IdentityFromContext(r.Context()); !ok ||
					r.Header.Get("Authorization") != "" ||
					r.Header.Get("Proxy-Authorization") != "" {
					http.Error(w, "invalid fixture identity", http.StatusForbidden)
					return
				}
				if r.URL.Path != "/mcp/fixture" {
					http.NotFound(w, r)
					return
				}
				broker.ServeHTTP(w, r)
			}))}}
	if selected == copilotGitHub {
		authority, route := copilotAccountRoute(upstream, tracker, journal)
		routes[authority] = route
	}
	guard := gateway.NewLeakGuard(routes, nil)
	transport,
		err := proxytransport.New(proxytransport.Config{Certificates: map[string]tls.Certificate{"api.openai.com": cert,
		"api.anthropic.com":                cert,
		"gateway.fixture":                  cert,
		"api.github.com":                   cert,
		"api.individual.githubcopilot.com": cert},
		Authenticate: func(_ context.Context,
			token string) (*gateway.ExecutionGrant,
			error) {
			if token != proxyToken {
				return nil, fmt.Errorf("invalid projected token")
			}
			f.mu.Lock()
			f.sessions++
			f.mu.Unlock()
			return identity, nil
		},
		Revalidate: func(context.Context,
			*gateway.ExecutionGrant) error {
			return nil
		},
		AllowedAuthority:   guard.Allows,
		AuditLogger:        journal,
		ProviderCredential: guard.ForwardsCredential,
		Handler:            guard})
	if err != nil {
		return out, err
	}
	proxy := httptest.NewUnstartedServer(transport)
	proxy.EnableHTTP2 = false
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	proxy.StartTLS()
	defer proxy.Close()
	out.MissingIdentityDenied = connectStatus(proxy.URL, authority, "", ca) == http.StatusUnauthorized
	out.UnknownAuthorityDenied = connectStatus(proxy.URL,
		"unregistered.fixture:443",
		proxyToken,
		ca) == http.StatusForbidden
	proxyURL, closeProxy, mode, err := harnessProxy(proxy.URL, ca, directory)
	if err != nil {
		return out, err
	}
	defer closeProxy()
	out.Proxy = mode
	env := []string{"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + directory,
		"XDG_CONFIG_HOME=" + filepath.Join(home,
			"config"),
		"XDG_DATA_HOME=" + filepath.Join(home,
			"data"),
		"XDG_CACHE_HOME=" + filepath.Join(home,
			"cache"),
		"XDG_STATE_HOME=" + filepath.Join(home,
			"state"),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home,
			".claude"),
		"NODE_EXTRA_CA_CERTS=" + caPath,
		"SSL_CERT_FILE=" + caPath,
		"HTTP_PROXY=" + proxyURL.String(),
		"HTTPS_PROXY=" + proxyURL.String(),
		"http_proxy=" + proxyURL.String(),
		"https_proxy=" + proxyURL.String(),
		"NO_PROXY=localhost,127.0.0.1",
		"no_proxy=localhost,127.0.0.1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"OPENCODE_DISABLE_AUTOUPDATE=true",
		"OPENCODE_DISABLE_MODELS_FETCH=true",
		"OPENCODE_DISABLE_PROJECT_CONFIG=true",
		"OPENCODE_DISABLE_CLAUDE_CODE=true",
		"OPENCODE_DISABLE_EXTERNAL_SKILLS=true",
		"OPENCODE_DISABLE_DEFAULT_PLUGINS=true",
		"OPENCODE_DISABLE_SHARE=true",
		"OPENCODE_DISABLE_LSP_DOWNLOAD=true"}
	out.Version, err = clientVersion(path, directory, env)
	if err != nil {
		return out, err
	}
	commandPath, args, env, err := harnessCommand(path, directory, selected, withTool, supervised, env)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	process := exec.CommandContext(ctx, commandPath, args...)
	process.WaitDelay = time.Second
	process.Dir = directory
	process.Env = env
	output, processErr := process.CombinedOutput()
	out.Output = string(output)
	if selected == opencodeHarness {
		list := exec.Command(path, "--pure", "session", "list", "--format", jsonFormat)
		list.Dir, list.Env = directory, env
		data, _ := list.Output()
		var sessions []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &sessions) == nil && len(sessions) == 1 {
			export := exec.Command(path, "--pure", "export", sessions[0].ID)
			export.Dir, export.Env = directory, env
			data, _ := export.Output()
			out.SessionExport = string(data)
		}
	}
	out.TimedOut = ctx.Err() != nil
	if process.ProcessState != nil {
		out.ExitCode = process.ProcessState.ExitCode()
	}
	out.JournaledDenial = journaledDenial(journal, identity.Execution.UID)
	out = observeCopilotAccount(out, selected, proxyURL, ca, journal, identity.Execution.UID)
	return inspectResult(out, f, ledger, selected, scenario, withTool, processErr)
}

func observeCopilotAccount(out result, selected string, proxyURL *url.URL, ca []byte,
	journal *diagnose.Journal, execution string) result {
	if selected != copilotGitHub {
		return out
	}
	if out.Scenario != deniedScenario {
		out.RegistryProbePassed = probeCopilotRegistry(proxyURL, ca)
	}
	for _, entry := range journal.Denials(execution, time.Time{}, time.Now()) {
		if strings.Contains(entry.Event.Operation, "/copilot/") ||
			strings.Contains(entry.Event.Operation, "/copilot_internal/") {
			out.AccountDenials++
		}
	}
	return out
}

func supervisorCommand(directory string, withTool bool) (string, []string, error) {
	path, err := exec.LookPath("python3")
	if err != nil {
		return "", nil, err
	}
	launch := filepath.Join(directory, "opencode-launch.py")
	if err := os.WriteFile(launch, []byte(harness.OpenCodeLaunch), 0600); err != nil {
		return "", nil, err
	}
	request := filepath.Join(directory, "request.json")
	task := "Call the fixture verify MCP tool and report its exact result."
	if !withTool {
		task = "Reply with " + answer
	}
	data, _ := json.Marshal(map[string]any{"task": task})
	if err := os.WriteFile(request, data, 0600); err != nil {
		return "", nil, err
	}
	return path, []string{launch, modelFlag, fixtureModel, "--request", request}, nil
}

// fixtureModelRoute is the model authority and handler for a harness: a
// gateway-held key for most, Copilot's own GitHub sign-in for copilotGitHub.
func fixtureModelRoute(selected string, config model.HandlerConfig) (string, http.Handler) {
	switch selected {
	case claudeHarness:
		config.ProviderAuth = modelauth.AnthropicAPIKey{Key: providerKey}
		return "api.anthropic.com:443", model.NewAnthropicHandler(config)
	case copilotGitHub:
		config.ProviderAuth = modelauth.Workload{}
		return model.CopilotIndividualAuthority, model.NewCopilotHandler(config)
	}
	return "api.openai.com:443", &model.Handler{Config: config}
}

// copilotAccountRoute serves Copilot's account requests on api.github.com as
// the gateway does, beside the GitHub capability, from the fixture upstream.
func copilotAccountRoute(upstream *httptest.Server, tracker *budget.Tracker,
	logger audit.Writer) (string, gateway.Route) {
	copilot, _ := model.ProviderFor(model.ProviderCopilot)
	relay := copilot.AccountRelay(modelauth.Workload{}, upstream.Client(), logger)
	relay.UpstreamURL = upstream.URL
	paths := make([]gateway.PathRoute, 0, len(copilot.AccountPrefixes))
	for _, prefix := range copilot.AccountPrefixes {
		paths = append(paths, gateway.PathRoute{Prefix: prefix,
			Route: gateway.Route{Capability: api.CapabilityModelInference, Tier: audit.TierSemantic, Handler: relay,
				Budgets: tracker, AuditLogger: logger, ProviderCredential: copilot.Name}})
	}
	return copilot.AccountAuthority, gateway.Route{Paths: paths}
}

func connectStatus(proxyURL, authority, token string, ca []byte) int {
	endpoint, _ := url.Parse(proxyURL)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	connection, err := tls.Dial("tcp", endpoint.Host, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13})
	if err != nil {
		return 0
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	header := ""
	if token != "" {
		header = "Proxy-Authorization: Bearer " + token + "\r\n"
	}
	_, err = fmt.Fprintf(connection, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", authority, authority, header)
	if err != nil {
		return 0
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return 0
	}
	defer func() { _ = response.Body.Close() }()
	return response.StatusCode
}

//nolint:goconst // Match literal fields in the clients' native terminal records.
func completion(selected string, r result) (bool, string) {
	if selected == claudeHarness {
		var data struct {
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal([]byte(r.Output), &data) != nil {
			return false, ""
		}
		return !data.IsError && data.Subtype == successScenario, data.Result
	}
	if selected == copilotHarness || selected == copilotGitHub {
		return copilotCompletion(r.Output)
	}
	var data struct {
		Messages []struct {
			Info struct {
				Role   string          `json:"role"`
				Finish string          `json:"finish"`
				Error  json.RawMessage `json:"error"`
				Time   struct {
					Completed int64 `json:"completed"`
				} `json:"time"`
			} `json:"info"`
			Parts []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Reason string `json:"reason"`
			} `json:"parts"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(r.SessionExport), &data) != nil || len(data.Messages) == 0 {
		return false, ""
	}
	last := data.Messages[len(data.Messages)-1]
	if last.Info.Role != "assistant" ||
		last.Info.Finish != "stop" ||
		len(last.Info.Error) > 0 ||
		last.Info.Time.Completed == 0 {
		return false, ""
	}
	var text strings.Builder
	stop := false
	for _, p := range last.Parts {
		if p.Type == "text" {
			text.WriteString(p.Text)
		}
		if p.Type == "step-finish" && p.Reason == "stop" {
			stop = true
		}
	}
	return stop, text.String()
}

// copilotCompletion reads Copilot's JSONL events: the run completed when its
// result record reports exit code zero after no session error, and its answer
// is the last assistant message that requested no tool.
func copilotCompletion(output string) (bool, string) {
	completed, failed, text := false, false, ""
	for line := range strings.SplitSeq(output, "\n") {
		var record struct {
			Type     string `json:"type"`
			ExitCode *int   `json:"exitCode"`
			Data     struct {
				Content      string            `json:"content"`
				ToolRequests []json.RawMessage `json:"toolRequests"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		switch record.Type {
		case "assistant.message":
			if len(record.Data.ToolRequests) == 0 {
				text = record.Data.Content
			}
		case "session.error":
			failed = true
		case "result":
			completed = record.ExitCode != nil && *record.ExitCode == 0
		}
	}
	return completed && !failed, text
}

// certificate returns a leaf for the fixture hosts and the PEM of the CA that
// signed it. Copilot's TLS stack refuses a CA certificate used as a leaf.
func certificate() (tls.Certificate, []byte, error) {
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Sproozi local harness fixture CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2),
		Subject:     pkix.Name{CommonName: "Sproozi local harness fixture"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"api.openai.com", "api.individual.githubcopilot.com", "api.github.com",
			"api.anthropic.com",
			"gateway.fixture"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, caTemplate, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leaf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	private := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	cert, err := tls.X509KeyPair(append(leaf, ca...), private)
	return cert, ca, err
}

func clientCommand(directory, selected string, withTool bool, env []string) ([]string, []string, error) {
	registered := selected
	if selected == copilotGitHub {
		registered = copilotHarness
	}
	files, err := harness.MCPConfig(registered, []string{"mcp.fixture"}, "https://gateway.fixture")
	if err != nil {
		return nil, nil, err
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(data), 0600); err != nil {
			return nil, nil, err
		}
	}
	prompt := "Complete the fixture task. Call the fixture verify MCP tool and report its exact result."
	if !withTool {
		prompt = "Reply with " + answer
	}
	var args []string
	switch selected {
	case copilotHarness:
		env = append(env, "COPILOT_HOME="+filepath.Join(directory, "home", ".copilot"),
			"COPILOT_PROVIDER_BASE_URL=https://api.openai.com/v1", "COPILOT_PROVIDER_TYPE=openai",
			"COPILOT_PROVIDER_WIRE_API=responses", "COPILOT_PROVIDER_API_KEY=sproozi-local-placeholder",
			"COPILOT_AUTO_UPDATE=false", "COPILOT_OFFLINE=true")
		args = []string{"--prompt", prompt, modelFlag, fixtureModel, outputFormatFlag, jsonFormat,
			"--additional-mcp-config", "@" + filepath.Join(directory, "copilot-mcp.json"),
			"--disable-builtin-mcps", "--allow-all", "--no-ask-user",
			"--no-auto-update"}
	case copilotGitHub:
		// No bring-your-own-key provider: Copilot signs in to GitHub with its
		// own token and calls Copilot's model API, which the gateway forwards.
		env = append(env, "COPILOT_HOME="+filepath.Join(directory, "home", ".copilot"), "COPILOT_AUTO_UPDATE=false")
		if fromLoginStore {
			if env, err = restoredCopilotLogin(directory, env); err != nil {
				return nil, nil, err
			}
		} else {
			env = append(env, "COPILOT_GITHUB_TOKEN="+copilotFixtureToken)
		}
		args = []string{"--prompt", prompt, modelFlag, fixtureModel, outputFormatFlag, jsonFormat,
			"--additional-mcp-config", "@" + filepath.Join(directory, "copilot-mcp.json"),
			"--disable-builtin-mcps", "--allow-all", "--no-ask-user",
			"--no-auto-update"}
	case claudeHarness:
		env = append(env, "ANTHROPIC_API_KEY=sproozi-local-placeholder", "ANTHROPIC_BASE_URL=https://api.anthropic.com")
		args = []string{"--print",
			modelFlag,
			"claude-sonnet-4-5-20250929",
			outputFormatFlag,
			jsonFormat,
			"--setting-sources",
			"",
			"--settings",
			`{"disableAllHooks":true}`,
			"--disable-slash-commands",
			"--strict-mcp-config",
			"--mcp-config",
			filepath.Join(directory,
				"claude-mcp.json"),
			"--no-session-persistence",
			"--dangerously-skip-permissions",
			prompt}
	default:
		env = append(env, "OPENCODE_CONFIG="+filepath.Join(directory, "opencode-mcp.json"), `OPENCODE_CONFIG_CONTENT={
"enabled_providers":["sproozi"],
"provider":{"sproozi":{"npm":"@ai-sdk/openai",
	"options":{"baseURL":"https://api.openai.com/v1",
	"apiKey":"sproozi-local-placeholder"},

"models":{"fixture-model":{"name":"fixture-model","limit":{"context":200000,"output":8192}}}}},
"share":"disabled","autoupdate":false,"plugin":[],"lsp":false,"permission":"allow"}`)
		args = []string{"--pure", "run", modelFlag, "sproozi/fixture-model", "--format", jsonFormat, prompt}
	}
	return env, args, nil
}

// Absent counters remain null: rejection before admission does not create a
// budget account or establish a sealed zero-usage receipt. Other lookup failures
// remain failures, even when the local provider observed no requests.
func displayUnits(units *int64) string {
	if units == nil {
		return "absent"
	}
	return fmt.Sprint(*units)
}

func inspectResult(out result,
	f *fixture,
	ledger *budget.MemoryLedger,
	selected,
	scenario string,
	withTool bool,
	processErr error) (result,
	error) {
	f.mu.Lock()
	out.ModelRequests = f.requests
	out.PolicyRequests = f.policyRequests
	out.RegistryRequests = f.registryRequests
	out.AccountRequests = append([]string(nil), f.accountRequests...)
	out.ToolCalls = f.tools
	out.ReceivedToolResult = f.receivedToolResult
	out.Diagnosed = f.diagnosed
	out.AuthenticatedSessions = f.sessions
	violations := append([]string{}, f.violations...)
	f.mu.Unlock()
	var err error
	out, err = observeAccounting(out, ledger)
	if err != nil {
		return out, err
	}
	completed, response := completion(selected, out)
	answered := processErr == nil && !out.TimedOut && completed && response == answer &&
		out.AuthenticatedSessions > 0 && len(violations) == 0
	out.Passed = accepted(out, scenario, withTool, answered, completed)
	out.Passed = out.Passed && out.MissingIdentityDenied && out.UnknownAuthorityDenied
	if selected == copilotGitHub && scenario != deniedScenario {
		out.Passed = out.Passed && out.PolicyRequests > 0 && out.RegistryRequests > 0 &&
			out.RegistryProbePassed && out.AccountDenials == 0
	}
	if out.Mode == "supervised" {
		if scenario != deniedScenario {
			out.Passed = out.Passed && recoveredAnswer(out.Output) == answer
		} else {
			out.Passed = out.Passed && out.ExitCode > 0
		}
	}
	if !out.Passed {
		return out,
			fmt.Errorf("%s %s did not meet acceptance; violations=%v output=%s",
				selected,
				scenario,
				violations,
				out.Output)
	}
	return out, nil
}

// The individual fixture account can skip registry discovery. Probe this
// independently observed URL through the authenticated TLS gateway as well;
// model completion alone must not stand in for account-route coverage.
func probeCopilotRegistry(proxyURL *url.URL, ca []byte) bool {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	request, err := http.NewRequest(http.MethodGet, "https://api.github.com/copilot/mcp_registry", nil)
	if err != nil {
		return false
	}
	request.Header.Set("Authorization", "Bearer "+copilotFixtureToken)
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	return err == nil && response.StatusCode == http.StatusOK &&
		string(body) == "{\"mcp_registries\":[],\"registry_access\":\"allow_all\"}\n"
}

func accepted(out result, scenario string, withTool, answered, completed bool) bool {
	switch scenario {
	case diagnoseScenario:
		// The agent's own request was refused and journaled, and the agent
		// learned why through the sproozi control connection.
		return answered && successfulUsage(out, false) && out.ToolCalls == 0 &&
			out.JournaledDenial && out.Diagnosed
	case successScenario:
		return answered && successfulUsage(out, withTool)
	default:
		return !out.TimedOut &&
			!completed &&
			out.ModelRequests == 0 &&
			(out.UnitsUsed == nil || *out.UnitsUsed == 0) &&
			(out.ReservedUnits == nil || *out.ReservedUnits == 0) &&
			out.ToolCalls == 0 && (out.ToolUnitsUsed == nil || *out.ToolUnitsUsed == 0) &&
			out.AuthenticatedSessions > 0 &&
			(strings.Contains(out.Output+out.SessionExport,
				"capability_denied") ||
				strings.Contains(out.Output+out.SessionExport,
					"does not request capability model.inference"))
	}
}

func journaledDenial(journal *diagnose.Journal, execution string) bool {
	for _, entry := range journal.Denials(execution, time.Time{}, time.Now()) {
		if strings.Contains(entry.Event.Operation, deniedHost) {
			return true
		}
	}
	return false
}

func observeAccounting(out result, ledger *budget.MemoryLedger) (result, error) {
	state, err := ledger.State(context.Background(), budget.AccountKey("fixture-run/model.inference"))
	if err != nil && (out.Scenario != deniedScenario || out.ModelRequests != 0 ||
		!errors.Is(err, budget.ErrAccountNotFound)) {
		return out, fmt.Errorf("observe model accounting: %w", err)
	}
	if err == nil {
		out.UnitsUsed = &state.UnitsUsed
		out.ReservedUnits = &state.ReservedUnits
	}
	toolState, err := ledger.State(context.Background(), budget.AccountKey("fixture-run/mcp.fixture"))
	if err != nil && (out.ToolCalls != 0 || !errors.Is(err, budget.ErrAccountNotFound)) {
		return out, fmt.Errorf("observe tool accounting: %w", err)
	}
	if err == nil {
		out.ToolUnitsUsed = &toolState.UnitsUsed
	}
	return out, nil
}

func successfulUsage(out result, withTool bool) bool {
	modelUsage := out.ModelRequests > 0 && out.UnitsUsed != nil &&
		*out.UnitsUsed == int64(15*out.ModelRequests) &&
		out.ReservedUnits != nil && *out.ReservedUnits == 0
	tool := !withTool || (out.ToolCalls == 1 && out.ToolUnitsUsed != nil &&
		*out.ToolUnitsUsed == 1 && out.ReceivedToolResult)
	return modelUsage && tool
}

func recoveredAnswer(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		var record struct {
			Type    string `json:"type"`
			Harness string `json:"harness"`
			Result  string `json:"result"`
		}
		if json.Unmarshal([]byte(line), &record) == nil &&
			record.Type == "sproozi_harness_completed" && record.Harness == opencodeHarness {
			return record.Result
		}
	}
	return ""
}

// harnessCommand is the stock client's command, or the supervisor's for a
// supervised run, with the client's environment.
func harnessCommand(path, directory, selected string, withTool, supervised bool,
	env []string) (string, []string, []string, error) {
	env, args, err := clientCommand(directory, selected, withTool, env)
	if err != nil || !supervised {
		return path, args, env, err
	}
	commandPath, args, err := supervisorCommand(directory, withTool)
	return commandPath, args, env, err
}

func clientVersion(path, directory string, env []string) (string, error) {
	v := exec.Command(path, "--version")
	v.Dir = directory
	v.Env = env
	version, err := v.CombinedOutput()
	return strings.TrimSpace(string(version)), err
}

// harnessProxy is the harness's proxy URL: the gateway with the token in it,
// as ordinary AgentRuns use, or with -forwarder the managed session's
// loopback forwarder.
func harnessProxy(gatewayURL string, ca []byte, directory string) (*url.URL, func(), string, error) {
	proxyURL, err := url.Parse(gatewayURL)
	if err != nil {
		return nil, nil, "", err
	}
	if !viaForwarder {
		proxyURL.User = url.UserPassword("sproozi", proxyToken)
		return proxyURL, func() {}, "gateway", nil
	}
	forwarder, err := startForwarder(gatewayURL, ca, directory)
	if err != nil {
		return nil, nil, "", err
	}
	proxyURL, err = url.Parse(forwarder.ProxyURL())
	return proxyURL, func() { _ = forwarder.Close() }, "forwarder", err
}

// startForwarder writes the fixture token where a projected token would be
// and starts the managed session's forwarder in front of the gateway.
func startForwarder(gatewayURL string, ca []byte, directory string) (*nativeproxy.Forwarder, error) {
	tokenPath := filepath.Join(directory, "gateway-token")
	if err := os.WriteFile(tokenPath, []byte(proxyToken+"\n"), 0o600); err != nil {
		return nil, err
	}
	trust := x509.NewCertPool()
	if !trust.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("fixture CA has no certificates")
	}
	endpoint, err := url.Parse(gatewayURL)
	if err != nil {
		return nil, err
	}
	return nativeproxy.Start(nativeproxy.Config{Gateway: endpoint, TokenPath: tokenPath, Trust: trust})
}

// restoredCopilotLogin writes Copilot's home as a managed session's starts
// from its login store: config.json holding the fixture sign-in in the
// registry's SignInFields alone, and settings.json letting Copilot keep its
// token there. A gh that knows no token stands in for any on the machine,
// which Copilot would otherwise prefer.
func restoredCopilotLogin(directory string, env []string) ([]string, error) {
	h, err := harness.Managed(harness.NativeCopilot)
	if err != nil {
		return nil, err
	}
	const login, host = "fixture", "https://github.com"
	account := host + ":" + login
	user := map[string]string{"host": host, "login": login}
	members := map[string]any{"authTokens": map[string]any{account: map[string]string{"token": copilotFixtureToken}},
		"copilotTokens": map[string]string{account: copilotFixtureToken}, "lastLoggedInUser": user,
		"loggedInUsers": []any{user}}
	restored := map[string]any{}
	for _, name := range h.SignInFields {
		value, ok := members[name]
		if !ok {
			return nil, fmt.Errorf("no fixture value for Copilot's sign-in member %s", name)
		}
		restored[name] = value
	}
	home := filepath.Join(directory, "home", ".copilot")
	stub := filepath.Join(directory, "no-gh")
	config, err := json.Marshal(restored)
	if err == nil {
		err = errors.Join(os.MkdirAll(home, 0o700), os.MkdirAll(stub, 0o700))
	}
	if err == nil {
		err = errors.Join(os.WriteFile(filepath.Join(home, h.SignInFile), config, 0o600),
			os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"storeTokenPlaintext":true}`), 0o600),
			os.WriteFile(filepath.Join(stub, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0o700))
	}
	return append(env, "PATH="+stub+string(os.PathListSeparator)+os.Getenv("PATH")), err
}
