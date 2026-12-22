package harness

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"

	"github.com/andrewmccall/sproozi/internal/agentcontract"
	"github.com/andrewmccall/sproozi/internal/deadline"

	"github.com/andrewmccall/sproozi/internal/nativeconfig"
)

const NativeRolloutMaxBytes int64 = 64 << 20

// NativeLaunch is the trusted fixed native terminal launch contract. Portable
// checkpoint contents do not supply these instructions, options or credentials.
type NativeLaunch struct {
	Harness           NativeKind          `json:"harness"`
	Deadline          time.Time           `json:"deadline,omitzero"`
	ThreadID          string              `json:"threadId"`
	ClientConfig      *NativeClientConfig `json:"clientConfig,omitempty"`
	Task              string              `json:"task,omitempty"`
	Instructions      string              `json:"instructions"`
	InstructionDigest string              `json:"instructionDigest"`
	Env               []string            `json:"env"`
	RolloutMaxBytes   int64               `json:"rolloutMaxBytes"`
	Model             string              `json:"model,omitempty"`
	Options           []string            `json:"options,omitempty"`
	// Args are the user's own harness arguments for this execution, appended
	// after the flags the supervisor sets. ValidateNativeArgs refuses the
	// flags Sproozi controls.
	Args           []string       `json:"args,omitempty"`
	Gateway        *NativeGateway `json:"gateway,omitempty"`
	TrustBundlePEM []byte         `json:"trustBundlePEM,omitempty"`
	// ProfileArchive is the user's profile for a Docker launch. Kubernetes
	// mounts the stored archive at NativeProfileArchive instead.
	ProfileArchive []byte `json:"profileArchive,omitempty"`
	// SignInDirectory holds the harness's own login file, outside the
	// session, for a Kubernetes launch whose runtime names a sign-in. The
	// supervisor restores the file into the native home before launch and,
	// when the directory is writable, saves it after the harness exits.
	SignInDirectory string `json:"signInDirectory,omitempty"`
	// RemoteName, when set, launches the harness so that remote control can
	// be switched on while it runs, and is the session's name in the
	// vendor's list (RemoteName, ADR 0098). Only an interactive launch of a
	// harness that signs in itself has one.
	RemoteName string `json:"remoteName,omitempty"`
}

// OfferRemote sets the launch's RemoteName where remote control is possible,
// and leaves it empty otherwise.
func (c *NativeLaunch) OfferRemote(name string) {
	if UnofferedRemote(c.Harness, c.SignInDirectory != "", c.Task, name) == "" {
		c.RemoteName = name
	}
}

// NativeUserInstructionsFile is the native user-level instruction file name
// inside each harness's native home, and of its harness's profile instructions.
// It is empty for a kind that is not managed.
func NativeUserInstructionsFile(kind NativeKind) string {
	h, err := Managed(kind)
	if err != nil {
		return ""
	}
	return h.InstructionsFile
}

// NativeGateway projects a fresh workload token only at activation. Its fixed
// token/trust paths are runtime-owned mounts outside the portable state pair.
type NativeGateway struct {
	Endpoint    string `json:"endpoint"`
	TokenPath   string `json:"tokenPath"`
	TrustBundle string `json:"trustBundle"`
}

const (
	sslTrustEnvironment      = "SSL_CERT_FILE"
	requestsTrustEnvironment = "REQUESTS_CA_BUNDLE"
	nodeTrustEnvironment     = "NODE_EXTRA_CA_CERTS"
	gitTrustEnvironment      = "GIT_SSL_CAINFO"
	curlTrustEnvironment     = "CURL_CA_BUNDLE"
	httpProxyEnvironment     = "HTTP_PROXY"
	httpsProxyEnvironment    = "HTTPS_PROXY"
	NativeLocalTrustBundle   = "/tmp/sproozi-native/ca.pem"
	NativeGatewayTokenPath   = "/var/run/sproozi/tokens/gateway/token"
	NativeGatewayTrustBundle = "/etc/sproozi/trust/ca-bundle.pem"
	// NativeProfileArchive is the session's stored profile on Kubernetes.
	NativeProfileArchive = "/etc/sproozi/profile-archive/profile.tar.gz"
	// NativeProfileArchiveMaxBytes bounds a compressed profile so it fits a
	// ConfigMap; NativeConfigureMaxBytes leaves room for it, base64 encoded,
	// beside the rest of a launch configuration.
	NativeProfileArchiveMaxBytes = 640 << 10
	NativeConfigureMaxBytes      = 256<<10 + ((NativeProfileArchiveMaxBytes+2)/3)*4
)

// nativeProxyEnvironment names every variable that points a harness at its
// proxy, in both spellings that clients read.
var nativeProxyEnvironment = []string{httpProxyEnvironment, httpsProxyEnvironment, "http_proxy", "https_proxy"}

func (g NativeGateway) Validate(env []string) error {
	endpoint, err := url.Parse(g.Endpoint)
	if err != nil || endpoint.Scheme != nativeHTTPScheme || endpoint.Host == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.ForceQuery || g.TokenPath != NativeGatewayTokenPath || g.TrustBundle != NativeGatewayTrustBundle {
		return errors.New("invalid projected native gateway binding")
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case httpProxyEnvironment, httpsProxyEnvironment, "ALL_PROXY", "NO_PROXY", sslTrustEnvironment, nodeTrustEnvironment, gitTrustEnvironment, requestsTrustEnvironment, curlTrustEnvironment:
			return errors.New("projected gateway conflicts with literal proxy environment")
		}
	}
	return nil
}

// Environment is the harness's launch environment. With a projected gateway
// binding, gatewayProxy is the supervisor's loopback forwarder
// (internal/nativeproxy), which adds the current projected token to each
// CONNECT, so a session outlives any one token; the token itself never
// enters the harness's environment.
func (c NativeLaunch) Environment(gatewayProxy string) ([]string, error) {
	env := append([]string{}, c.Env...)
	if len(c.TrustBundlePEM) > 0 {
		if c.Gateway != nil {
			return nil, errors.New("local and projected trust bindings conflict")
		}
		if err := installNativeTrust(c.TrustBundlePEM); err != nil {
			return nil, err
		}
		for _, key := range []string{sslTrustEnvironment, nodeTrustEnvironment, gitTrustEnvironment, requestsTrustEnvironment, curlTrustEnvironment} {
			env = append(env, key+"="+NativeLocalTrustBundle)
		}
	}
	if c.Gateway == nil {
		if gatewayProxy != "" {
			return nil, errors.New("gateway forwarder without a projected gateway binding")
		}
		return env, nil
	}
	if err := c.Gateway.Validate(env); err != nil {
		return nil, err
	}
	proxy, err := url.Parse(gatewayProxy)
	if err != nil || proxy.Scheme != "http" || proxy.Hostname() != "127.0.0.1" || proxy.Port() == "" || proxy.User == nil || proxy.Path != "" || proxy.RawQuery != "" {
		return nil, errors.New("projected gateway requires the loopback gateway forwarder")
	}
	for _, key := range nativeProxyEnvironment {
		env = append(env, key+"="+proxy.String())
	}
	env = append(env, "NO_PROXY=", "no_proxy=")
	for _, key := range []string{sslTrustEnvironment, nodeTrustEnvironment, gitTrustEnvironment, requestsTrustEnvironment, curlTrustEnvironment} {
		env = append(env, fmt.Sprintf("%s=%s", key, c.Gateway.TrustBundle))
	}
	return env, nil
}

func installNativeTrust(data []byte) error {
	if len(data) > 64<<10 {
		return errors.New("native trust bundle exceeds limit")
	}
	remaining := data
	count := 0
	for len(bytes.TrimSpace(remaining)) > 0 {
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return errors.New("native trust bundle must contain only certificates")
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return errors.New("invalid native trust certificate")
		}
		remaining = rest
		count++
	}
	if count == 0 {
		return errors.New("native trust bundle has no certificates")
	}
	f, err := os.OpenFile(NativeLocalTrustBundle, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if os.IsExist(err) {
		existing, readErr := os.ReadFile(NativeLocalTrustBundle)
		if readErr != nil || !bytes.Equal(existing, data) {
			return errors.New("native trust bundle changed")
		}
		return nil
	}
	if err != nil {
		return errors.New("native trust bundle installation failed")
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// validTask reports that the launch has no task, or one its harness takes.
func (c NativeLaunch) validTask() bool {
	return c.Task == "" || utf8.RuneCountInString(c.Task) <= agentcontract.MaxTaskRunes &&
		!strings.ContainsRune(c.Task, 0) && strings.TrimSpace(c.Task) != "" && c.Harness.TakesTask()
}

// validRemote reports that the launch has no remote control, or may have it.
func (c NativeLaunch) validRemote() bool {
	return c.RemoteName == "" || ValidRemoteName(c.RemoteName) &&
		UnofferedRemote(c.Harness, c.SignInDirectory != "", c.Task, c.RemoteName) == ""
}

// Validate checks the trusted launch at the native process boundary.
func (c NativeLaunch) Validate(now time.Time) error {
	if err := c.Harness.Validate(); err != nil {
		return err
	}
	if deadline.At(c.Deadline).Passed(now) || (c.ThreadID != "" && !codexThreadID.MatchString(c.ThreadID)) ||
		c.Env == nil || c.RolloutMaxBytes <= 0 || c.RolloutMaxBytes > NativeRolloutMaxBytes ||
		len(c.ProfileArchive) > NativeProfileArchiveMaxBytes {
		return errors.New("invalid native launch contract")
	}
	if c.SignInDirectory != "" && c.SignInDirectory != api.SignInDirectory {
		return errors.New("native sign-in must come from the controller's sign-in directory")
	}
	if !c.validTask() {
		return fmt.Errorf("native task requires bounded nonempty %s input", TaskKindList())
	}
	if !c.validRemote() {
		return errors.New("remote control requires an interactive launch of a harness that signs in itself")
	}
	if c.Task != "" && c.ThreadID != "" {
		// A task is a session's first launch, which starts a new
		// conversation; its completion must be its own turn.
		return errors.New("native task launch cannot resume a conversation")
	}
	if err := ValidateNativeArgs(c.Harness, c.Args); err != nil {
		return err
	}
	if c.Instructions == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(c.Instructions))) != c.InstructionDigest {
		return errors.New("trusted instructions do not match digest")
	}
	if c.Gateway != nil {
		if err := c.Gateway.Validate(c.Env); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, entry := range c.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.ContainsAny(key+value, "\x00") || seen[key] {
			return errors.New("invalid explicit native environment")
		}
		seen[key] = true
		if reservedEnvironment(key) {
			return errors.New("native environment cannot replace fixed home or workspace")
		}
	}
	if err := c.ClientConfig.Validate(c.Harness); err != nil {
		return err
	}
	return nativeconfig.ValidateHarness(string(c.Harness), c.Model, c.Options)
}

// NativeCredential is how a managed harness reaches its model provider (ADR
// 0047): a key or a sign-in token the gateway holds, or its own sign-in.
type NativeCredential string

const (
	CredentialKey    NativeCredential = "key"
	CredentialToken  NativeCredential = "token"
	CredentialSignIn NativeCredential = "sign-in"
)

// nativePlaceholder is the public value a workload sends where the gateway
// supplies, or forwards, the real credential.
const nativePlaceholder = "sproozi-worker-placeholder"

// NativeBaseEnvironment is the public, credential-free environment shared by
// both backends. Each authority adds its own fresh proxy/token binding. A
// harness that signs in itself gets no provider key placeholder, which would
// otherwise take precedence over its own sign-in (ADR 0047). Copilot also
// gets no GitHub placeholder then: it prefers GH_TOKEN to its own /login, so
// its supervisor gives that placeholder to the agent's shell only.
func NativeBaseEnvironment(kind NativeKind, executionUID string, credential NativeCredential) ([]string, error) {
	if err := kind.Validate(); err != nil {
		return nil, err
	}
	switch credential {
	case CredentialKey, CredentialToken, CredentialSignIn:
	default:
		return nil, fmt.Errorf("unknown native credential %q", credential)
	}
	env := []string{"PATH=/opt/git/bin:/usr/local/bin:/usr/bin:/bin", "TERM=xterm-256color", "LANG=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "SPROOZI_EXECUTION_UID=" + executionUID}
	h, _ := Managed(kind)
	if !h.SignInYieldsGitHubToken || credential != CredentialSignIn {
		env = append(env, "GH_TOKEN="+nativePlaceholder)
	}
	switch {
	case credential == CredentialSignIn:
		return env, nil
	case credential == CredentialToken && h.TokenEnv != "":
		return append(env, h.TokenEnv+"="+h.TokenPlaceholder), nil
	}
	return append(env, h.KeyEnv+"="+nativePlaceholder), nil
}

// reservedEnvironment reports a variable a launch's explicit environment may
// not set: the fixed home and workspace variables, and each managed
// harness's ReservedEnv.
func reservedEnvironment(key string) bool {
	switch key {
	case "HOME", "PWD", "KUBECONFIG":
		return true
	}
	return slices.ContainsFunc(registry, func(h Harness) bool { return slices.Contains(h.ReservedEnv, key) })
}
