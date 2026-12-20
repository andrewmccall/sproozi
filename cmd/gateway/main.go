// Command gateway is the single workload-facing authenticated proxy listener.
// It composes every semantic capability behind one inspected transport.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	authentication "k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	budgetkubernetes "github.com/andrewmccall/sproozi/internal/budget/kubernetes"
	"github.com/andrewmccall/sproozi/internal/certificates"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	"github.com/andrewmccall/sproozi/internal/endpoints"
	"github.com/andrewmccall/sproozi/internal/endpoints/destination"
	githubgateway "github.com/andrewmccall/sproozi/internal/endpoints/github"
	kubernetesgateway "github.com/andrewmccall/sproozi/internal/endpoints/kubernetes"
	mcpgateway "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	packagesgateway "github.com/andrewmccall/sproozi/internal/endpoints/packages"
	"github.com/andrewmccall/sproozi/internal/gateway"
	gatewaykubernetes "github.com/andrewmccall/sproozi/internal/gateway/kubernetes"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	modelauthkube "github.com/andrewmccall/sproozi/internal/modelauth/kubernetes"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

const defaultHost = certificates.GatewayHost

// Startup errors name the installed object that supplies each value so an
// administrator knows what to fix. ConfigMaps shipped by config/default carry
// its sproozi- name prefix; Secrets and ConfigMaps the administrator creates
// keep the names config/manager/gateway.yaml references. test/manifests checks
// every name here against the rendered install.
const (
	modelCredentialsSource = "Secret sproozi-system/model-gateway-credentials"
	modelAuthSource        = "ConfigMap sproozi-system/model-gateway-auth"
	githubAppSource        = "Secret sproozi-system/capability-proxy-github-app"
	gatewayTLSSource       = "Secret sproozi-system/sproozi-gateway-tls"
	chatGPTSessionSource   = "Secret sproozi-system/model-gateway-chatgpt"
	egressProfilesSource   = "ConfigMap sproozi-system/sproozi-egress-gateway-profiles"
	modelPricingSource     = "ConfigMap sproozi-system/sproozi-model-gateway-pricing"
	mcpServersSource       = "ConfigMap sproozi-system/sproozi-mcp-servers"
	openAIKeyName          = "openai-api-key"
	anthropicKeyName       = "anthropic-api-key"
)

// healthAddress serves only the readiness probe. It opens after startup
// validation and the TLS listener succeed, answers a fixed body, and the
// default-deny NetworkPolicy keeps it unreachable from other Pods.
const healthAddress = ":8081"

var scheme = runtime.NewScheme()

type startupConfig struct {
	enabled              map[sprooziv1alpha1.CapabilityKind]bool
	host                 string
	listenerCert         tls.Certificate
	certificates         map[string]tls.Certificate
	certFile, keyFile    string
	profiles             *destination.ProfileStore
	pricing              *modelgateway.PricingTable
	openAIKey            string
	anthropicKey         string
	openAIToken          string
	anthropicToken       string
	copilotToken         string
	openAIUpstreamURL    string
	anthropicUpstreamURL string
	modelAuthMode        string
	appID                int64
	installationID       int64
	privateKey           []byte
	mcpRegistry          *mcpgateway.Registry
	admission            connectionLimits
	maxModelCall         time.Duration
	ledgerRetention      time.Duration
	// agentNamespace holds the AgentRuns and their sandboxes; credentialNamespace
	// holds the ChatGPT sign-in Secret; budgetNamespace holds the budget ledgers.
	agentNamespace, credentialNamespace, budgetNamespace string
	// gitBaseURL and apiBaseURL are the GitHub upstream origins.
	gitBaseURL, apiBaseURL string
	// modelDiagnostics turns on provider-response diagnostics on stderr.
	modelDiagnostics bool
	// proxy describes the outgoing proxy by scheme, host and port only.
	proxy string
}

// Defaults for the settings an empty or unset variable leaves open.
const (
	defaultAgentNamespace   = "sproozi-agents"
	defaultSystemNamespace  = "sproozi-system"
	defaultGitBaseURL       = "https://github.com"
	defaultGitHubAPIBaseURL = "https://api.github.com"
)

// connectionLimits are the administrator-tunable gateway connection limits. They
// must fit the gateway's memory limit; see proxytransport.DefaultMaxConnections.
type connectionLimits struct {
	maxConnections          int
	maxSessionsPerExecution int
}

const (
	maxConnectionsEnv          = "SPROOZI_GATEWAY_MAX_CONNECTIONS"
	maxSessionsPerExecutionEnv = "SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION"
)

func loadConnectionLimits() (connectionLimits, error) {
	connections, err := boundedInteger(maxConnectionsEnv,
		proxytransport.DefaultMaxConnections, proxytransport.MaxConnectionsLimit)
	if err != nil {
		return connectionLimits{}, err
	}
	sessions, err := boundedInteger(maxSessionsPerExecutionEnv,
		min(proxytransport.DefaultMaxSessionsPerExecution, connections), proxytransport.MaxSessionsPerExecutionLimit)
	if err != nil {
		return connectionLimits{}, err
	}
	if sessions > connections {
		return connectionLimits{}, fmt.Errorf("%s (%d) must not exceed %s (%d): "+
			"check the gateway Deployment environment", maxSessionsPerExecutionEnv, sessions, maxConnectionsEnv, connections)
	}
	return connectionLimits{maxConnections: connections, maxSessionsPerExecution: sessions}, nil
}

// maxModelCallEnv sets the longest one model call may stream, in seconds. A
// policy's maxModelCallSeconds can only lower it.
const maxModelCallEnv = "SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS"

// loadGatewayLimits reads the connection limits and the model call maximum.
func loadGatewayLimits() (connectionLimits, time.Duration, error) {
	admission, err := loadConnectionLimits()
	if err != nil {
		return connectionLimits{}, 0, err
	}
	seconds, err := boundedInteger(maxModelCallEnv, int(proxytransport.DefaultMaxModelCallDuration/time.Second),
		int(proxytransport.MaxModelCallDurationLimit/time.Second))
	return admission, time.Duration(seconds) * time.Second, err
}

// memoryLimitEnv carries the container memory limit in bytes, from a
// resourceFieldRef on limits.memory. The gateway sets its Go memory limit to
// 90% of it, so the garbage collector works harder before the kernel would
// kill the process. An explicit GOMEMLIMIT takes precedence, but the variable
// is still validated so a broken Deployment does not go unnoticed.
const memoryLimitEnv = "SPROOZI_GATEWAY_MEMORY_LIMIT"

// Environment variables that select model credentials.
const (
	openAIKeyEnv      = "OPENAI_API_KEY"
	copilotTokenEnv   = "COPILOT_SIGN_IN_TOKEN"
	openAITokenEnv    = "OPENAI_SIGN_IN_TOKEN"
	anthropicTokenEnv = "ANTHROPIC_SIGN_IN_TOKEN"
	anthropicKeyEnv   = "ANTHROPIC_API_KEY"
	modelAuthModeEnv  = "MODEL_AUTH_MODE"
)

// minContainerMemoryLimit is the smallest container memory limit the gateway
// accepts. Below it a 90% Go memory limit would leave the garbage collector
// running continuously, and a mistyped value (bytes vs Mi) is the likely cause.
const minContainerMemoryLimit = 64 << 20

// memoryLimit is the Go memory limit the gateway runs with and where it came from.
type memoryLimit struct {
	// bytes is the limit to set; zero keeps the runtime's own setting.
	bytes  int64
	source string
}

// goMemoryLimit validates memoryLimitEnv and chooses the Go memory limit.
func goMemoryLimit() (memoryLimit, error) {
	raw := strings.TrimSpace(os.Getenv(memoryLimitEnv))
	var container int64
	if raw != "" {
		var err error
		container, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || container < minContainerMemoryLimit {
			return memoryLimit{}, fmt.Errorf("%s=%q must be the container memory limit in bytes, at least %d (64Mi): "+
				"check limits.memory on the gateway Deployment", memoryLimitEnv, raw, minContainerMemoryLimit)
		}
	}
	if explicit := os.Getenv(goMemLimitEnv); explicit != "" {
		return memoryLimit{source: "GOMEMLIMIT=" + explicit}, nil
	}
	if raw == "" {
		return memoryLimit{source: "the Go runtime default, as neither GOMEMLIMIT nor " + memoryLimitEnv + " is set"}, nil
	}
	return memoryLimit{bytes: container / 10 * 9, source: fmt.Sprintf("90%% of %s=%d", memoryLimitEnv, container)}, nil
}

func boundedInteger(key string, fallback, upper int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > upper {
		return 0, fmt.Errorf("%s=%q must be an integer from 1 to %d: check the gateway Deployment environment",
			key, raw, upper)
	}
	return value, nil
}

// loadGitHubApp reads and checks the GitHub App identity the pull request
// module signs in with.
func loadGitHubApp() (appID, installationID int64, privateKey []byte, err error) {
	appID, err = githubAppInteger(githubAppIDEnv, "app-id")
	if err != nil {
		return 0, 0, nil, err
	}
	installationID, err = githubAppInteger(githubAppInstallationIDEnv, "installation-id")
	if err != nil {
		return 0, 0, nil, err
	}
	privateKey, err = os.ReadFile(os.Getenv(githubAppPrivateKeyPathEnv))
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil, fmt.Errorf("GitHub App private key is missing: create key private-key.pem in %s",
			githubAppSource)
	}
	if err != nil {
		return 0, 0, nil, fmt.Errorf("read GitHub App private key (key private-key.pem in %s): %w", githubAppSource, err)
	}
	validation := newUpstreamClient(time.Minute)
	if _, err := githubgateway.NewAppTokenProvider(appID, installationID, privateKey, validation); err != nil {
		return 0, 0, nil, fmt.Errorf("invalid GitHub App private key (key private-key.pem in %s): %w",
			githubAppSource, err)
	}
	return appID, installationID, privateKey, nil
}

func loadStartupConfig() (*startupConfig, error) {
	// Go would ignore a proxy value it cannot use and connect directly.
	proxy, err := upstream.Check()
	if err != nil {
		return nil, err
	}
	enabled, err := enabledCapabilities()
	if err != nil {
		return nil, err
	}
	admission, maxModelCall, err := loadGatewayLimits()
	if err != nil {
		return nil, err
	}
	ledgerRetention, err := loadLedgerRetention()
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(envOrDefault(gatewayHostEnv, defaultHost))
	certFile, keyFile := os.Getenv(gatewayCertFileEnv), os.Getenv(gatewayKeyFileEnv)
	if certFile == "" || keyFile == "" {
		return nil, errors.New("gateway TLS certificate and key are required: " +
			"set SPROOZI_GATEWAY_CERT_FILE and SPROOZI_GATEWAY_KEY_FILE to tls.crt and tls.key " +
			"from " + gatewayTLSSource)
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load gateway TLS certificate (keys tls.crt and tls.key in %s): %w", gatewayTLSSource, err)
	}
	profileData := []byte("{}")
	if enabled[sprooziv1alpha1.CapabilityNetworkEgress] {
		profileData, err = os.ReadFile(envOrDefault(egressProfilesPathEnv, "/etc/sproozi/egress/profiles.json"))
		if err != nil {
			return nil, fmt.Errorf("read egress profiles (key profiles.json in %s): %w", egressProfilesSource, err)
		}
	}
	profiles, err := destination.LoadProfileStore(profileData)
	if err != nil {
		return nil, err
	}
	mcpRegistry, err := loadMCPRegistry(host)
	if err != nil {
		return nil, err
	}
	var pricing *modelgateway.PricingTable
	openAIKey, anthropicKey, modelAuthMode := "", "", ""
	openAIToken, anthropicToken, copilotToken := "", "", ""
	openAIUpstreamURL := envOrDefault(openAIUpstreamURLEnv, modelgateway.OpenAIUpstreamURL)
	anthropicUpstreamURL := envOrDefault(anthropicUpstreamURLEnv, modelgateway.AnthropicUpstreamURL)
	if enabled[sprooziv1alpha1.CapabilityModelInference] {
		pricingFile, err := os.Open(envOrDefault(modelPricingPathEnv, "/etc/sproozi/model/pricing.json"))
		if err != nil {
			return nil, fmt.Errorf("read model pricing (key pricing.json in %s): %w", modelPricingSource, err)
		}
		var pricingErr error
		pricing, pricingErr = modelgateway.LoadPricingTable(pricingFile)
		closeErr := pricingFile.Close()
		if pricingErr != nil {
			return nil, pricingErr
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close model pricing: %w", closeErr)
		}
		openAIToken, anthropicToken, copilotToken = readSignInTokens()
		openAIKey, anthropicKey, modelAuthMode, err = loadModelCredentials(openAIUpstreamURL, openAIToken, anthropicToken)
		if err != nil {
			return nil, err
		}
		err = checkSignInTokens(modelAuthMode, openAIKey, anthropicKey, openAIToken, anthropicToken, copilotToken)
		if err != nil {
			return nil, err
		}
		if err := validateModelUpstream("OPENAI_UPSTREAM_URL", openAIUpstreamURL); err != nil {
			return nil, err
		}
		if err := validateModelUpstream("ANTHROPIC_UPSTREAM_URL", anthropicUpstreamURL); err != nil {
			return nil, err
		}
	}
	var appID, installationID int64
	var privateKey []byte
	if enabled[sprooziv1alpha1.CapabilityGitHubPullRequest] {
		appID, installationID, privateKey, err = loadGitHubApp()
		if err != nil {
			return nil, err
		}
	}
	perHost := map[string]tls.Certificate{}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return nil, err
	}
	hosts := inspectionHosts(host, enabled, profiles, mcpRegistry)
	if enabled[sprooziv1alpha1.CapabilityModelInference] {
		// Hosts another capability or an egress profile routes stay, such as
		// github.com and api.github.com for pull requests.
		withoutModel := maps.Clone(enabled)
		delete(withoutModel, sprooziv1alpha1.CapabilityModelInference)
		owned := inspectionHosts(host, withoutModel, profiles, mcpRegistry)
		pruneModelHosts(hosts, owned, providerModes(&startupConfig{modelAuthMode: modelAuthMode,
			openAIKey: openAIKey, anthropicKey: anthropicKey, openAIToken: openAIToken, anthropicToken: anthropicToken,
			copilotToken: copilotToken}))
	}
	if err := checkInspectedHostLimit(hosts, profiles); err != nil {
		return nil, err
	}
	for name := range hosts {
		if err := leaf.VerifyHostname(name); err != nil {
			return nil, fmt.Errorf("gateway certificate in %s does not cover configured host %q: "+
				"reissue the certificate with %q in its subjectAltName", gatewayTLSSource, name, name)
		}
		perHost[name] = certificate
	}
	gitBaseURL, err := githubOrigin(gitBaseURLEnv, envOrDefault(gitBaseURLEnv, defaultGitBaseURL))
	if err != nil {
		return nil, err
	}
	apiBaseURL, err := githubOrigin(apiBaseURLEnv, envOrDefault(apiBaseURLEnv, defaultGitHubAPIBaseURL))
	if err != nil {
		return nil, err
	}
	cfg := &startupConfig{
		enabled: enabled,
		host:    host, listenerCert: certificate, certificates: perHost, certFile: certFile, keyFile: keyFile,
		profiles: profiles, pricing: pricing, openAIKey: openAIKey, anthropicKey: anthropicKey, modelAuthMode: modelAuthMode,
		openAIToken: openAIToken, anthropicToken: anthropicToken, copilotToken: copilotToken,
		openAIUpstreamURL: openAIUpstreamURL, anthropicUpstreamURL: anthropicUpstreamURL,
		appID: appID, installationID: installationID, privateKey: privateKey,
		mcpRegistry: mcpRegistry, admission: admission, maxModelCall: maxModelCall,
		ledgerRetention:     ledgerRetention,
		agentNamespace:      envOrDefault(agentNamespaceEnv, defaultAgentNamespace),
		credentialNamespace: envOrDefault(credentialNamespaceEnv, defaultSystemNamespace),
		budgetNamespace:     envOrDefault(budgetNamespaceEnv, defaultSystemNamespace),
		gitBaseURL:          gitBaseURL,
		apiBaseURL:          apiBaseURL,
		modelDiagnostics:    os.Getenv(modelDiagnosticsEnv) == "true",
		proxy:               proxy,
	}
	for _, problem := range unroutedDestinations(cfg) {
		log.Print(problem)
	}
	return cfg, nil
}

// checkInspectedHostLimit refuses more inspected hosts than the transport
// serves. Only the egress profiles can grow the set without bound, so the
// error names them and how many hosts they contribute.
func checkInspectedHostLimit(hosts map[string]bool, profiles *destination.ProfileStore) error {
	if len(hosts) <= proxytransport.MaxInspectedHosts {
		return nil
	}
	fromProfiles := map[string]bool{}
	for _, dest := range profiles.Destinations() {
		if hosts[dest.Host] {
			fromProfiles[dest.Host] = true
		}
	}
	return fmt.Errorf("the gateway inspects at most %d hosts, but this configuration needs %d, "+
		"%d of them destination hosts in key profiles.json of %s: list at most %d destination hosts there",
		proxytransport.MaxInspectedHosts, len(hosts), len(fromProfiles), egressProfilesSource,
		proxytransport.MaxInspectedHosts-(len(hosts)-len(fromProfiles)))
}

// pruneModelHosts keeps the hosts each provider's credential needs and drops
// every other model host, so a gateway with keys needs no extra certificate
// names. A credential that forwards the harness's own sign-in, or one for a
// provider with no API host such as Copilot, needs every model, sign-in and
// account host; any other needs the API host. A model.inference semantic
// authority outside the provider table is never served, so its host is
// dropped too. It never drops a host in owned, which other capabilities and
// egress profiles route. modes are the credentials' modes by provider, as
// providerModes chooses them.
func pruneModelHosts(hosts, owned map[string]bool, modes map[string]string) {
	needed := map[string]bool{}
	for name, mode := range modes {
		provider, _ := modelgateway.ProviderFor(name)
		for _, host := range provider.Hosts(mode == modelauth.WorkloadMode || !provider.HasAPIAuthority()) {
			needed[host] = true
		}
	}
	var candidates []string
	for _, provider := range modelgateway.Providers() {
		candidates = append(candidates, provider.Hosts(true)...)
	}
	for authority, capability := range endpoints.SemanticAuthorities {
		if capability == sprooziv1alpha1.CapabilityModelInference {
			host, _, _ := net.SplitHostPort(authority)
			candidates = append(candidates, host)
		}
	}
	for _, host := range candidates {
		if needed[host] {
			hosts[host] = true
		} else if !owned[host] {
			delete(hosts, host)
		}
	}
}

// readSignInTokens reads gateway-held sign-in tokens, such as one from claude
// setup-token, which a provider without an API key attaches (ADR 0047). Each
// is read once and trimmed, so a blank value is no token wherever it is used.
func readSignInTokens() (openAI, anthropic, copilot string) {
	return strings.TrimSpace(os.Getenv(openAITokenEnv)), strings.TrimSpace(os.Getenv(anthropicTokenEnv)),
		strings.TrimSpace(os.Getenv(copilotTokenEnv))
}

// checkSignInTokens rejects a token that is not one line or that competes with
// the provider's API key or with chatgpt mode.
func checkSignInTokens(mode, openAIKey, anthropicKey, openAI, anthropic, copilot string) error {
	for _, token := range []struct{ env, key, value, apiKey string }{
		{openAITokenEnv, "openai-sign-in-token", openAI, openAIKey},
		{anthropicTokenEnv, "anthropic-sign-in-token", anthropic, anthropicKey},
		{copilotTokenEnv, "copilot-sign-in-token", copilot, ""},
	} {
		if strings.ContainsAny(token.value, "\r\n") {
			return errors.New(token.env + " is invalid: key " + token.key + " in " +
				modelCredentialsSource + " must be a single line")
		}
		if token.value != "" && token.apiKey != "" {
			return errors.New(token.env + " and the provider's API key are both set in " + modelCredentialsSource +
				": keep one")
		}
	}
	if openAI != "" && mode == modelauth.ChatGPTMode {
		return errors.New("OPENAI_SIGN_IN_TOKEN can't be used in chatgpt mode, which holds its own sign-in")
	}
	return nil
}

// loadModelCredentials reads the API keys and the authentication mode. A
// sign-in token from readSignInTokens satisfies api_key mode's need for a
// credential.
func loadModelCredentials(openAIUpstreamURL, openAIToken, anthropicToken string) (string, string, string, error) {
	openAIKey := strings.TrimSpace(os.Getenv(openAIKeyEnv))
	anthropicKey := strings.TrimSpace(os.Getenv(anthropicKeyEnv))
	for _, credential := range []struct{ env, key, value string }{
		{openAIKeyEnv, openAIKeyName, openAIKey},
		{anthropicKeyEnv, anthropicKeyName, anthropicKey},
	} {
		if strings.ContainsAny(credential.value, "\r\n") {
			return "", "", "", errors.New(credential.env + " is invalid: key " + credential.key + " in " +
				modelCredentialsSource + " must be a single line")
		}
	}
	mode := envOrDefault(modelAuthModeEnv, modelauth.APIKeyMode)
	if mode != modelauth.APIKeyMode && mode != modelauth.ChatGPTMode && mode != modelauth.WorkloadMode {
		return "", "", "", fmt.Errorf("MODEL_AUTH_MODE=%q must be api_key, chatgpt or workload: check key mode in %s",
			mode, modelAuthSource)
	}
	if mode == modelauth.ChatGPTMode && openAIUpstreamURL != modelgateway.OpenAIUpstreamURL {
		return "", "", "", errors.New("ChatGPT plan usage requires the public OpenAI API upstream")
	}
	if mode == modelauth.APIKeyMode && openAIKey == "" && anthropicKey == "" &&
		openAIToken == "" && anthropicToken == "" {
		return "", "", "", errors.New("OPENAI_API_KEY or ANTHROPIC_API_KEY is required in api_key mode: " +
			"set key openai-api-key or anthropic-api-key in " + modelCredentialsSource +
			", or set key mode to chatgpt in " + modelAuthSource)
	}
	return openAIKey, anthropicKey, mode, nil
}

func inspectionHosts(host string, enabled map[sprooziv1alpha1.CapabilityKind]bool,
	profiles *destination.ProfileStore, registry *mcpgateway.Registry,
) map[string]bool {
	hosts := map[string]bool{host: true}
	for authority, cap := range endpoints.SemanticAuthorities {
		if enabled[cap] {
			name, _, _ := net.SplitHostPort(authority)
			hosts[name] = true
		}
	}
	for _, dest := range profiles.Destinations() {
		if slices.Contains(registry.Authorities(), net.JoinHostPort(dest.Host, strconv.Itoa(dest.Port))) {
			continue // Remote MCP providers are not inspected workload routes.
		}
		hosts[dest.Host] = true
	}
	return hosts
}

func loadMCPRegistry(gatewayHost string) (*mcpgateway.Registry, error) {
	data := []byte(`{"servers":{}}`)
	if registryPath := os.Getenv(mcpServersPathEnv); registryPath != "" {
		var err error
		data, err = os.ReadFile(registryPath)
		if err != nil {
			return nil, errors.New("MCP registry is unavailable: check key servers.json in " + mcpServersSource)
		}
	}
	registry, err := mcpgateway.LoadRegistry(data, mcpgateway.CredentialDirectory)
	if err != nil {
		return nil, err
	}
	for _, authority := range registry.Authorities() {
		name, _, _ := net.SplitHostPort(authority)
		if name == gatewayHost {
			return nil, errors.New("MCP upstream cannot use the gateway host")
		}
	}
	return registry, nil
}

func enabledCapabilities() (map[sprooziv1alpha1.CapabilityKind]bool, error) {
	supported := []sprooziv1alpha1.CapabilityKind{
		sprooziv1alpha1.CapabilityKubernetesRead,
		sprooziv1alpha1.CapabilityModelInference,
		sprooziv1alpha1.CapabilityGitHubPullRequest,
		sprooziv1alpha1.CapabilityPackagesInstall,
		sprooziv1alpha1.CapabilityNetworkEgress,
	}
	enabled := map[sprooziv1alpha1.CapabilityKind]bool{}
	for item := range strings.SplitSeq(envOrDefault(enabledCapabilitiesEnv, "kubernetes.read"), ",") {
		cap := sprooziv1alpha1.CapabilityKind(strings.TrimSpace(item))
		if !slices.Contains(supported, cap) {
			return nil, fmt.Errorf("SPROOZI_ENABLED_CAPABILITIES lists unknown capability %q", cap)
		}
		enabled[cap] = true
	}
	return enabled, nil
}

func githubAppInteger(key, secretKey string) (int64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		// The Deployment references the Secret as optional, so a missing Secret
		// or key arrives as an empty variable.
		return 0, fmt.Errorf("%s is missing: create key %s in %s, or remove github.pull_request "+
			"from SPROOZI_ENABLED_CAPABILITIES", key, secretKey, githubAppSource)
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer: check key %s in %s", key, secretKey, githubAppSource)
	}
	return value, nil
}

// providerAuth chooses one provider's credential (ADR 0047): its gateway
// API key, then its gateway-held sign-in token, then in workload mode the
// harness's own sign-in. ok is false when the provider has none. A provider
// the gateway has no key or token setting for can only forward a sign-in.
func providerAuth(cfg *startupConfig, name string) (auth modelauth.Authenticator, ok bool) {
	var key, token string
	switch name {
	case modelgateway.ProviderOpenAI:
		key, token = cfg.openAIKey, cfg.openAIToken
	case modelgateway.ProviderAnthropic:
		key, token = cfg.anthropicKey, cfg.anthropicToken
	case modelgateway.ProviderCopilot:
		key, token = "", cfg.copilotToken
	}
	provider, _ := modelgateway.ProviderFor(name)
	switch {
	case key != "" && provider.APIKey != nil:
		return provider.APIKey(key), true
	case token != "":
		return modelauth.Token{Value: token, Headers: provider.TokenHeaders}, true
	case cfg.modelAuthMode == modelauth.WorkloadMode:
		return modelauth.Workload{}, true
	}
	return nil, false
}

// modelCredentials are each provider's one credential, keyed by provider
// name; a provider without one is absent. In chatgpt mode the gateway's
// ChatGPT sign-in is OpenAI's.
func modelCredentials(cfg *startupConfig, chatGPT modelauth.SessionStore) map[string]modelauth.Authenticator {
	credentials := map[string]modelauth.Authenticator{}
	for name, mode := range providerModes(cfg) {
		if mode == modelauth.ChatGPTMode {
			credentials[name] = modelauth.NewChatGPT(chatGPT, modelauth.NewRefreshClient())
		} else {
			credentials[name], _ = providerAuth(cfg, name)
		}
	}
	return credentials
}

// providerModes are the mode of each provider's credential, keyed by
// provider name, without building it; a provider without one is absent.
func providerModes(cfg *startupConfig) map[string]string {
	modes := map[string]string{}
	for _, provider := range modelgateway.Providers() {
		if auth, ok := providerAuth(cfg, provider.Name); ok {
			modes[provider.Name] = auth.Mode()
		}
	}
	if cfg.modelAuthMode == modelauth.ChatGPTMode {
		modes[modelgateway.ProviderOpenAI] = modelauth.ChatGPTMode
	}
	return modes
}

// modelRoutes are the provider table's routes for each provider with a
// credential, or none when model inference is disabled.
func modelRoutes(cfg *startupConfig, auditLogger audit.Writer, modelClient *http.Client,
	drain *modelgateway.Drain, chatGPT modelauth.SessionStore,
	remote func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess,
	account func(context.Context, *gateway.ExecutionGrant) bool,
) []modelgateway.ServedRoute {
	if !cfg.enabled[sprooziv1alpha1.CapabilityModelInference] {
		return nil
	}
	config := modelgateway.RouteConfig{
		Remote: remote, Account: account,
		Handler: modelgateway.HandlerConfig{Pricing: cfg.pricing, AuditLogger: auditLogger, HTTPClient: modelClient,
			Drain: drain},
		// The administrator's API origins; every other model authority keeps
		// the table's.
		Upstreams: map[string]string{modelgateway.OpenAIAuthority: cfg.openAIUpstreamURL,
			modelgateway.AnthropicAuthority: cfg.anthropicUpstreamURL},
	}
	if cfg.modelDiagnostics {
		// Administrator opt-in: bounded provider errors only, separate from audit.
		// Never log prompts, model text, reasoning, raw bodies or auth headers.
		config.Handler.Diagnostics = func(d modelgateway.ResponseDiagnostic) { _ = json.NewEncoder(os.Stderr).Encode(d) }
	}
	credentials := modelCredentials(cfg, chatGPT)
	var routes []modelgateway.ServedRoute
	for _, provider := range modelgateway.Providers() {
		if auth, ok := credentials[provider.Name]; ok {
			config := config
			if remote != nil {
				config.Remote = ownRemote(provider.RemoteHarness, remote)
			}
			routes = append(routes, provider.Routes(auth, config)...)
		}
	}
	return routes
}

// ownRemote serves kind's remote control only to a session registered for kind.
// This gateway serves every provider, so without it a session with its own
// remote control on could use another harness's.
func ownRemote(kind harness.NativeKind, remote func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess,
) func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess {
	return func(ctx context.Context, grant *gateway.ExecutionGrant) modelgateway.RemoteAccess {
		if grant == nil || grant.Harness == "" || grant.Harness != kind {
			return modelgateway.RemoteNone
		}
		return remote(ctx, grant)
	}
}

// unroutedDestinations explains each egress profile destination that
// composeDispatcher creates no route for, because a built-in service or a
// registered MCP server owns its address. Such a destination has never been
// served, so it is reported rather than refused: refusing it would stop an
// installation that works without it.
func unroutedDestinations(cfg *startupConfig) []string {
	if !cfg.enabled[sprooziv1alpha1.CapabilityNetworkEgress] {
		return nil
	}
	var unrouted []string
	for _, dest := range cfg.profiles.Destinations() {
		authority := net.JoinHostPort(dest.Host, strconv.Itoa(dest.Port))
		owner := string(endpoints.SemanticAuthorities[authority])
		if owner == "" && cfg.mcpRegistry != nil && slices.Contains(cfg.mcpRegistry.Authorities(), authority) {
			owner = "mcp.<name> of the MCP server registered there"
		}
		if owner == "" {
			continue
		}
		names := cfg.profiles.ProfilesWith(dest)
		for i, name := range names {
			names[i] = strconv.Quote(name)
		}
		unrouted = append(unrouted, fmt.Sprintf("Created no egress route for %s in egress profile %s: only capability %s "+
			"reaches it; grant that capability and remove the destination from the profile",
			authority, strings.Join(names, ", "), owner))
	}
	return unrouted
}

func composeDispatcher(
	cfg *startupConfig, handlers map[sprooziv1alpha1.CapabilityKind]http.Handler,
	mcpHandler http.Handler, models []modelgateway.ServedRoute,
) gateway.Dispatcher {
	routes := gateway.Dispatcher{}
	host := cfg.host
	// Named MCP capabilities and the Sproozi control connection share the
	// gateway's own authority. The module chooses the exact account only after
	// authenticating the requested path.
	for _, port := range []string{"443", "8443"} {
		routes[net.JoinHostPort(host, port)] = gateway.Route{Admission: gateway.AdmitSelected,
			Tier: audit.TierProtocol, Handler: mcpHandler}
	}
	if cfg.mcpRegistry != nil {
		for _, authority := range cfg.mcpRegistry.Authorities() {
			routes[authority] = gateway.Route{Tier: audit.TierProtocol}
		}
	}
	for authority, cap := range endpoints.SemanticAuthorities {
		// Reserve semantic authorities even when a module is disabled. Generic
		// egress must never become a weaker fallback for a semantic service.
		// A model authority stays closed unless a provider route below
		// serves it, so one outside the provider table is never served.
		route := gateway.Route{Capability: cap, Tier: audit.TierSemantic}
		if cfg.enabled[cap] && cap != sprooziv1alpha1.CapabilityModelInference {
			route.Handler = handlers[cap]
		}
		routes[authority] = route
	}
	// A provider route serves its reserved authority, or is a path route of
	// a host another capability owns. A provider that forwards each
	// harness's own sign-in marks its routes so the transport keeps the
	// credential (ADR 0047).
	for _, served := range models {
		route := routes[served.Authority]
		if served.Prefix != "" {
			route.Paths = append(route.Paths, gateway.PathRoute{Prefix: served.Prefix, Route: served.Route})
		} else {
			paths := route.Paths
			route = served.Route
			route.Paths = paths
		}
		routes[served.Authority] = route
	}
	if cfg.enabled[sprooziv1alpha1.CapabilityNetworkEgress] {
		for _, dest := range cfg.profiles.Destinations() {
			authority := net.JoinHostPort(dest.Host, strconv.Itoa(dest.Port))
			if _, semantic := routes[authority]; semantic {
				continue
			}
			routes[authority] = gateway.Route{Capability: sprooziv1alpha1.CapabilityNetworkEgress,
				Tier:    audit.TierDestination,
				Handler: handlers[sprooziv1alpha1.CapabilityNetworkEgress]}
		}
	}
	return routes
}

// gatewayDeps are what composeGateway builds the handlers from: the
// gateway's own clients and credentials, or a test's in-process fakes.
type gatewayDeps struct {
	journal      *diagnose.Journal
	budgets      *budget.Tracker
	drain        *modelgateway.Drain
	upstream     *http.Client
	model        *http.Client
	kubeURL      *url.URL
	kube         *http.Client
	githubTokens githubgateway.TokenProvider
	chatGPT      modelauth.SessionStore
	// mcp is the named MCP servers' client; nil uses the default transport.
	mcp *http.Client
	// remote reports what a session may use of remote control; nil serves
	// none.
	remote func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess
	// account reports whether a session may use its harness's account beyond
	// the model; nil allows none of it.
	account func(context.Context, *gateway.ExecutionGrant) bool
}

// composeGateway builds every handler, composes the dispatcher, attaches
// the budget tracker and journal, and refuses a route without a valid
// admission. main and the route contract test both call it.
func composeGateway(cfg *startupConfig, deps gatewayDeps) (gateway.Dispatcher, error) {
	kube := kubernetesgateway.NewHandler(kubernetesgateway.HandlerConfig{Upstream: deps.kubeURL,
		Client:           deps.kube,
		MaxResponseBytes: 8 << 20,
		AuditLogger:      deps.journal})
	handlers := map[sprooziv1alpha1.CapabilityKind]http.Handler{sprooziv1alpha1.CapabilityKubernetesRead: kube}
	models := modelRoutes(cfg, deps.journal, deps.model, deps.drain, deps.chatGPT, deps.remote, deps.account)
	if cfg.enabled[sprooziv1alpha1.CapabilityGitHubPullRequest] {
		handlers[sprooziv1alpha1.CapabilityGitHubPullRequest] = &githubgateway.Handler{Config: githubgateway.HandlerConfig{
			TokenProvider: deps.githubTokens,
			AuditLogger:   deps.journal,
			GitBaseURL:    cfg.gitBaseURL,
			APIBaseURL:    cfg.apiBaseURL,
			HTTPClient:    deps.upstream}}
	}
	handlers[sprooziv1alpha1.CapabilityPackagesInstall] = &packagesgateway.Handler{Config: packagesgateway.HandlerConfig{
		HTTPClient:  deps.upstream,
		AuditLogger: deps.journal}}
	handlers[sprooziv1alpha1.CapabilityNetworkEgress] = &destination.Handler{Config: destination.HandlerConfig{
		Profiles:    cfg.profiles,
		AuditLogger: deps.journal,
		HTTPClient:  deps.upstream}}
	named := mcpgateway.NewHandler(mcpgateway.HandlerConfig{Registry: cfg.mcpRegistry, HTTPClient: deps.mcp,
		Budgets: deps.budgets, AuditLogger: deps.journal})
	dispatcher := composeDispatcher(cfg, handlers, diagnose.NewControl(deps.journal, named), models)
	attachAccounting(dispatcher, deps.budgets, deps.journal)
	if err := dispatcher.Validate(); err != nil {
		return nil, err
	}
	return dispatcher, nil
}

// attachAccounting gives every route and path route the shared budget tracker
// and audit writer.
func attachAccounting(dispatcher gateway.Dispatcher, budgets *budget.Tracker, auditLogger audit.Writer) {
	for authority, route := range dispatcher {
		route.Budgets, route.AuditLogger = budgets, auditLogger
		for i := range route.Paths {
			route.Paths[i].Route.Budgets, route.Paths[i].Route.AuditLogger = budgets, auditLogger
		}
		dispatcher[authority] = route
	}
}

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sprooziv1alpha1.AddToScheme(scheme))
}

func main() {
	cfg, err := loadStartupConfig()
	if err != nil {
		log.Fatal(err)
	}
	host := cfg.host
	memory, err := goMemoryLimit()
	if err != nil {
		log.Fatal(err)
	}
	if memory.bytes > 0 {
		debug.SetMemoryLimit(memory.bytes)
	}
	if current := debug.SetMemoryLimit(-1); current == math.MaxInt64 {
		log.Printf("Go memory limit is unlimited, from %s", memory.source)
	} else {
		log.Printf("Go memory limit is %d bytes, from %s", current, memory.source)
	}
	log.Printf("Outgoing proxy: %s", cfg.proxy)
	// The authority watch cache logs through controller-runtime.
	ctrl.SetLogger(zap.New())
	drain := modelgateway.NewDrain()

	config, err := ctrl.GetConfig()
	if err != nil {
		log.Fatal(err)
	}
	// TokenReview, the ledger and the authority cache all reach this API; a
	// proxy chosen by accident would hold the gateway's authentication path.
	if err := upstream.CheckAPIHost(config); err != nil {
		log.Fatal(err)
	}
	controlPlane, err := upstream.NewControlPlaneClient(config)
	if err != nil {
		log.Fatal(err)
	}
	clientset, err := authentication.NewForConfigAndClient(config, controlPlane)
	if err != nil {
		log.Fatal(err)
	}
	runtimeClient, err := client.New(config, client.Options{Scheme: scheme, HTTPClient: controlPlane})
	if err != nil {
		log.Fatal(err)
	}
	authorityClient, err := startAuthorityCache(context.Background(), config, controlPlane, cfg.agentNamespace)
	if err != nil {
		log.Fatal(err)
	}
	authenticator := gatewaykubernetes.NewAuthenticator(clientset, "sproozi-gateway", runtimeClient, cfg.agentNamespace).
		WithWatchCache(authorityClient)
	httpClient := newUpstreamClient(upstream.CallTimeout)
	modelClient := newModelClient()
	// The journal forwards every audit record unchanged and retains recent
	// denials for each execution's own sproozi diagnose tool.
	auditLogger := diagnose.NewJournal(audit.NewLogger(os.Stdout), diagnose.Limits{})
	// The shared gateway is the only component that receives Kubernetes API
	// credentials. Build the upstream transport from its own in-cluster
	// rest.Config so workload ServiceAccount tokens can never be forwarded to
	// Kubernetes and no workload-specific RBAC is required.
	kubeClient, kubeHost, err := newKubernetesUpstreamClient(config)
	if err != nil {
		log.Fatal(err)
	}
	kubeURL, err := url.Parse(kubeHost)
	if err != nil || kubeURL.Scheme == "" || kubeURL.Host == "" {
		log.Fatal("invalid in-cluster Kubernetes API host")
	}
	var tokenProvider githubgateway.TokenProvider
	if cfg.enabled[sprooziv1alpha1.CapabilityGitHubPullRequest] {
		tokenProvider, err = githubgateway.NewAppTokenProvider(cfg.appID, cfg.installationID, cfg.privateKey, httpClient)
		if err != nil {
			log.Fatal(err)
		}
	}
	var chatGPT modelauth.SessionStore
	if cfg.modelAuthMode == modelauth.ChatGPTMode && cfg.enabled[sprooziv1alpha1.CapabilityModelInference] {
		// The ChatGPT credential stays in sproozi-system, where the gateway's
		// access to it is limited to the one named Secret.
		store := modelauthkube.SessionStore{Client: runtimeClient,
			Namespace: cfg.credentialNamespace}
		if err := checkChatGPTSession(context.Background(), store); err != nil {
			log.Fatal(err)
		}
		chatGPT = store
	}

	// Unknown authorities are absent and are denied before an upstream call.
	budgetNamespace := cfg.budgetNamespace
	budgets := budget.NewTrackerWithLedger(budgetkubernetes.NewLedger(runtimeClient, budgetNamespace))
	// Every current reservation carries a lease, so a pending reservation
	// without one can only come from a gateway from before leases. Settle
	// those before serving, then keep recovering expired leases.
	legacySweep := func(ctx context.Context) error {
		return budgetkubernetes.Sweep(ctx, runtimeClient, budgetNamespace, time.Now(), true)
	}
	if !sweepLegacyOnce(context.Background(), legacySweep) {
		go retryLegacySweep(context.Background(), legacySweep, time.Second, budgetkubernetes.SweepInterval)
	}
	startLedgerMaintenance(runtimeClient, budgetNamespace, cfg.ledgerRetention)
	warnSystemConfigWrites(context.Background(), clientset, os.Stderr)
	dispatcher, err := composeGateway(cfg, gatewayDeps{journal: auditLogger, budgets: budgets, drain: drain,
		upstream: httpClient, model: modelClient, kubeURL: kubeURL, kube: kubeClient,
		githubTokens: tokenProvider, chatGPT: chatGPT, remote: authenticator.Remote, account: authenticator.Account})
	if err != nil {
		log.Fatal(err)
	}
	guard := gateway.NewLeakGuard(dispatcher, nil)
	serving, err := startCertificateReloader(cfg, host)
	if err != nil {
		log.Fatal(err)
	}
	transport, err := proxytransport.New(proxytransport.Config{
		Certificates:       cfg.certificates,
		Serving:            serving,
		Authenticate:       authenticator.Authenticate,
		Revalidate:         authenticator.Revalidate,
		Handler:            guard,
		AllowedAuthority:   guard.Allows,
		ProviderCredential: guard.ForwardsCredential,
		Upgrade:            guard.Upgrades,
		AuditLogger:        auditLogger,

		MaxConnections:          cfg.admission.maxConnections,
		MaxSessionsPerExecution: cfg.admission.maxSessionsPerExecution,
		MaxModelCallDuration:    cfg.maxModelCall,
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("shared gateway listening on :8443 for %s", host)
	listener, err := net.Listen("tcp", ":8443")
	if err != nil {
		log.Fatal(err)
	}
	healthListener, err := net.Listen("tcp", healthAddress)
	if err != nil {
		log.Fatal(err)
	}
	go func() { log.Fatal(newHealthServer().Serve(healthListener)) }()
	server := proxytransport.NewServer(":8443", serving, transport)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	go drainOnSignal(signals, server.Close, drain, func() { os.Exit(0) })
	if err := server.ServeTLS(transport.LimitListener(listener), "", ""); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	select {} // drainOnSignal exits once model calls have settled
}

// sweepLegacyOnce runs one startup recovery of legacy reservations and
// reports whether it succeeded.
func sweepLegacyOnce(ctx context.Context, sweep func(context.Context) error) bool {
	attemptCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := sweep(attemptCtx); err != nil {
		log.Printf("Failed to recover legacy budget reservations; retrying: %v", err)
		return false
	}
	return true
}

// retryLegacySweep repeats the startup recovery of legacy reservations with
// backoff until it succeeds once. Every reservation this gateway makes has a
// lease, so the pass is safe while the gateway serves.
func retryLegacySweep(ctx context.Context, sweep func(context.Context) error, initial, ceiling time.Duration) {
	for delay := initial; ; delay = min(2*delay, ceiling) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if sweepLegacyOnce(ctx, sweep) {
			return
		}
	}
}

// sweepLedgers recovers expired reservation leases across every budget
// ledger at start and then every interval, so an idle account does not keep a
// reservation that a stopped gateway left unsettled.
func sweepLedgers(ctx context.Context, c client.Client, namespace string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		sweepCtx, cancel := context.WithTimeout(ctx, interval)
		if err := budgetkubernetes.Sweep(sweepCtx, c, namespace, time.Now(), false); err != nil {
			log.Printf("Failed to recover expired budget reservations: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// startLedgerMaintenance recovers expired leases every minute and prunes
// settled ledgers of deleted runs every hour.
func startLedgerMaintenance(c client.Client, namespace string, retention time.Duration) {
	go sweepLedgers(context.Background(), c, namespace, budgetkubernetes.SweepInterval)
	go pruneLedgerLoop(context.Background(), c, namespace, retention, ledgerPruneInterval)
}

// ledgerPruneInterval is how often settled ledgers of deleted runs are removed.
const ledgerPruneInterval = time.Hour

// pruneLedgerLoop deletes the ledgers of runs that no longer exist once they
// are settled and older than retention, so ledger storage is bounded by the
// runs the cluster retains.
func pruneLedgerLoop(ctx context.Context, c client.Client, namespace string, retention, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		pruneCtx, cancel := context.WithTimeout(ctx, interval)
		if deleted, err := pruneLedgers(pruneCtx, c, namespace, time.Now(), retention); err != nil {
			log.Printf("Failed to prune budget ledgers: %v", err)
		} else if deleted > 0 {
			log.Printf("Pruned %d budget ledgers of deleted AgentRuns", deleted)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pruneLedgers reads every AgentRun first: a ledger is pruned only if its run
// is absent from that complete list. A failed list prunes nothing.
func pruneLedgers(ctx context.Context, c client.Client, namespace string, now time.Time,
	retention time.Duration,
) (int, error) {
	var runs sprooziv1alpha1.AgentRunList
	if err := c.List(ctx, &runs); err != nil {
		return 0, fmt.Errorf("list AgentRuns: %w", err)
	}
	live := make(map[string]bool, len(runs.Items))
	for i := range runs.Items {
		live[string(runs.Items[i].UID)] = true
	}
	return budgetkubernetes.Prune(ctx, c, namespace, now, retention, func(uid string) bool { return live[uid] })
}

// loadLedgerRetention reads BUDGET_LEDGER_RETENTION with the rest of the
// startup configuration, so a bad value stops the gateway before it serves.
// A period under an hour could delete a ledger before a run that was just
// deleted is gone from every component's view.
func loadLedgerRetention() (time.Duration, error) {
	retention, err := durationEnv(budgetLedgerRetentionEnv, budgetkubernetes.DefaultRetention)
	if err != nil {
		return 0, err
	}
	if retention < time.Hour {
		return 0, fmt.Errorf("BUDGET_LEDGER_RETENTION must be at least 1h, got %s", retention)
	}
	return retention, nil
}

// durationEnv reads a positive Go duration from name, or returns fallback.
func durationEnv(name string, fallback time.Duration) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", name, raw)
	}
	return value, nil
}

// drainTimeout bounds the wait for model calls to settle on shutdown. It
// fits inside terminationGracePeriodSeconds (45) in config/manager/gateway.yaml
// with room for the settlement writes themselves.
const drainTimeout = 30 * time.Second

// drainOnSignal stops the gateway on SIGTERM: it stops accepting connections,
// ends every model call as interrupted so each settles its reservation with
// an estimate, then exits. A call still unsettled at drainTimeout is left to
// the ledger's recovery of abandoned reservations.
func drainOnSignal(signals <-chan os.Signal, stopAccepting func() error, drain *modelgateway.Drain, exit func()) {
	<-signals
	log.Printf("Stopping: draining model calls for up to %s", drainTimeout)
	_ = stopAccepting()
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if err := drain.Shutdown(ctx); err != nil {
		log.Printf("Model calls did not settle before exit; the ledger will recover their reservations: %v", err)
	}
	exit()
}

// authorityCacheSyncTimeout bounds startup while the watch cache lists the
// authority objects. The gateway is not ready until the cache has synced.
const authorityCacheSyncTimeout = 2 * time.Minute

// newUpstreamClient returns a client for GitHub, App token, package and
// egress calls, built by the upstream package like every outgoing client
// (ADR 0001). It refuses redirects, which could carry an injected credential
// to a host the policy did not name.
func newUpstreamClient(timeout time.Duration) *http.Client {
	return upstream.NewClient(upstream.NewTransport(upstream.TransportOptions{}),
		upstream.ClientOptions{Timeout: timeout})
}

// newModelClient returns the provider client. A harness that disconnects
// cancels the upstream call. It refuses redirects, as the model handler and
// the relays also do on their copies: Go would keep X-Api-Key on a redirect
// to another host.
func newModelClient() *http.Client {
	transport := upstream.NewTransport(upstream.TransportOptions{ResponseHeaderTimeout: upstream.ModelHeaderTimeout})
	return upstream.NewClient(transport, upstream.ClientOptions{})
}

// newKubernetesUpstreamClient returns the client that carries sandbox
// requests to the Kubernetes API with the gateway's own credentials, and the
// API host. upstream.NewKubernetesClient gives it the same proxy rule as the
// other outgoing clients (ADR 0001). It refuses redirects, as the Kubernetes
// handler also does on its copy: client-go would send the gateway's bearer
// token to the redirect's target.
func newKubernetesUpstreamClient(config *rest.Config) (*http.Client, string, error) {
	// The handler clears this Timeout for watches, which it bounds by their
	// timeoutSeconds instead.
	kubeClient, err := upstream.NewKubernetesClient(config,
		upstream.ClientOptions{Timeout: kubernetesReadTimeout})
	if err != nil {
		return nil, "", err
	}
	return kubeClient, config.Host, nil
}

// kubernetesReadTimeout bounds a get, list or log read. Watches last up to
// their timeoutSeconds (at most 300) plus a margin instead, cut short by the
// inspected connection's remaining request time.
const kubernetesReadTimeout = 120 * time.Second

// startAuthorityCache starts the watch cache that serves revalidation of open
// sessions, and returns a client that reads AgentRun, AgentTemplate,
// AgentPolicy and agent-namespace ServiceAccount objects from it. The existing
// shared-gateway ClusterRole already grants list and watch on these. Other
// types read through to the API server: managed-session registration
// ConfigMaps and sandbox Pods carry the source revocation of a session move,
// so a watch delay there could let source and destination overlap. Any other
// cached type fails instead of silently starting a cluster-wide informer.
func startAuthorityCache(ctx context.Context, config *rest.Config, httpClient *http.Client,
	agentNamespace string) (client.Client, error) {
	authorityCache, err := cache.New(config, cache.Options{
		HTTPClient:                  httpClient,
		Scheme:                      scheme,
		ReaderFailOnMissingInformer: true,
		DefaultTransform:            cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ServiceAccount{}: {Namespaces: map[string]cache.Config{agentNamespace: {}}},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create authority watch cache: %w", err)
	}
	for _, object := range []client.Object{&sprooziv1alpha1.AgentRun{}, &sprooziv1alpha1.AgentTemplate{},
		&sprooziv1alpha1.AgentPolicy{}, &corev1.ServiceAccount{}} {
		if _, err := authorityCache.GetInformer(ctx, object); err != nil {
			return nil, fmt.Errorf("watch %T for gateway authority: %w", object, err)
		}
	}
	go func() {
		if err := authorityCache.Start(ctx); err != nil {
			log.Fatalf("authority watch cache stopped: %v", err)
		}
	}()
	syncCtx, cancel := context.WithTimeout(ctx, authorityCacheSyncTimeout)
	defer cancel()
	if !authorityCache.WaitForCacheSync(syncCtx) {
		return nil, errors.New("authority watch cache did not sync: check the shared-gateway ClusterRole " +
			"grants list and watch on agentruns, agenttemplates, agentpolicies and serviceaccounts")
	}
	return client.New(config, client.Options{Scheme: scheme, HTTPClient: httpClient, Cache: &client.CacheOptions{
		Reader: authorityCache, DisableFor: []client.Object{&corev1.ConfigMap{}, &corev1.Pod{}},
	}})
}

// checkChatGPTSession fails startup with the Secret, key and command that fix
// a missing or unusable ChatGPT credential. Errors never include token material.
func checkChatGPTSession(ctx context.Context, store modelauth.SessionStore) error {
	session, err := store.Load(ctx)
	if err != nil {
		return fmt.Errorf("ChatGPT credential Secret is unavailable (%v): create key %s in %s "+
			"from the credential file that `make demo-chatgpt-login` saves",
			err, modelauthkube.SessionSecretKey, chatGPTSessionSource)
	}
	if err := session.Validate(); err != nil {
		return fmt.Errorf("%w (key %s in %s): run `bash hack/demo/chatgpt-login.sh --reauthorize` "+
			"(or `make demo-chatgpt-login CHATGPT_REAUTHORIZE=1`) and load the new credential into that Secret",
			err, modelauthkube.SessionSecretKey, chatGPTSessionSource)
	}
	return nil
}

// newHealthServer answers the kubelet readiness probe. It runs only once
// startup validation has passed and the TLS listener is bound, so readiness
// means the gateway can accept workloads. It exposes nothing else.
func newHealthServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	return &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 4 << 10}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// Provider destinations are trusted operator configuration; workloads continue
// to use the reserved semantic authority and cannot choose an upstream. Both
// providers receive credentials, so each must be a bare https origin.
func validateModelUpstream(name, value string) error {
	origin, err := url.Parse(value)
	if err != nil || origin.Scheme != "https" || origin.Host == "" ||
		origin.User != nil || value != "https://"+origin.Host {
		return fmt.Errorf("%s must be an https origin", name)
	}
	return nil
}

// githubOrigin checks value, the GitHub upstream that the variable name set
// or its default. GitHub calls carry the installation token, so a
// set value must be an https URL with a host and no user information, query
// or fragment. A path is allowed, as GitHub Enterprise Server's API has one.
// The error names the variable, not its value, which could hold a secret.
func githubOrigin(name, value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%s must be an https URL with a host and no user information, query or fragment", name)
	}
	// The handlers append a path that begins with a slash, so a trailing
	// slash would give "//owner/repo"; drop one, and keep a path such as
	// /api/v3.
	return strings.TrimSuffix(value, "/"), nil
}

// warnSystemConfigWrites reports any grant that lets the gateway write the
// ConfigMaps in sproozi-system that hold its own configuration (ADR 0045). It
// changes nothing; an administrator removes the binding.
func warnSystemConfigWrites(ctx context.Context, clients authentication.Interface, out io.Writer) {
	for _, verb := range []string{"create", "update", "patch", "delete"} {
		attributes := &authorizationv1.ResourceAttributes{
			Namespace: defaultSystemNamespace, Resource: "configmaps", Verb: verb}
		review, err := clients.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx,
			&authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attributes},
			}, metav1.CreateOptions{})
		if err != nil {
			return
		}
		if review.Status.Allowed {
			_, _ = fmt.Fprintf(out, "WARNING: the gateway can %s ConfigMaps in sproozi-system, "+
				"which hold its own configuration; remove the Role or binding that grants it (ADR 0045)\n", verb)
			return
		}
	}
}
