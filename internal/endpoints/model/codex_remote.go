package model

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// maxCodexRemoteBody bounds one of Codex's remote-control requests, which hold
// a few short fields.
const maxCodexRemoteBody = 4 << 10

// maxCodexEnrolments bounds the devices one visit adds to the account. Codex
// enrols once, and again only if OpenAI no longer knows the device.
const maxCodexEnrolments = 8

// The forms of the values Codex 0.178.0 sends for remote control. OpenAI's own
// IDs are opaque, so only their size is bounded.
var (
	codexInstallationForm = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	codexIDForm           = regexp.MustCompile(`^[!-~]{1,128}$`)
	codexVersionForm      = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,32}$`)
	codexArchForm         = regexp.MustCompile(`^(x86_64|aarch64)$`)
	codexTextForm         = regexp.MustCompile(`^[ -~]{1,512}$`)
	codexTokenForm        = regexp.MustCompile(`^Bearer [!-~]+$`)
)

const (
	codexCredentialHeader   = "Authorization"
	codexInstallationHeader = "X-Codex-Installation-Id"
	codexNameHeader         = "X-Codex-Name"
)

// codexRemoteRoutes are the requests Codex was recorded making for remote
// control beside the relay: it enrols or refreshes its device, and makes a
// pairing code. The requests with which an app lists, controls or removes an
// account's devices are others, which no session is served.
var codexRemoteRoutes = []RemoteRoute{
	codexRemoteRoute("/enroll", codexHostHeaders, maxCodexEnrolments, func() codexRemoteBody { return new(codexEnroll) }),
	codexRemoteRoute("/refresh", codexHostHeaders, 0, func() codexRemoteBody { return new(codexRefresh) }),
	codexRemoteRoute("/pair", codexPairHeaders, 0, func() codexRemoteBody { return new(codexPair) }),
}

// codexHeaders are the headers a request may carry, each with its form. Any
// other is left out: Codex works without it, and OpenAI might read it as
// something nobody here knows about.
type codexHeaders map[string]*regexp.Regexp

var codexPairHeaders = codexHeaders{codexCredentialHeader: codexTokenForm, "Originator": codexTextForm, "User-Agent": codexTextForm}

var codexHostHeaders = codexHeaders{codexCredentialHeader: codexTokenForm, "Originator": codexTextForm, "User-Agent": codexTextForm,
	"Chatgpt-Account-Id": codexIDForm, codexInstallationHeader: codexInstallationForm}

var codexRelayHeaders = codexHeaders{codexCredentialHeader: codexTokenForm, codexInstallationHeader: codexInstallationForm,
	"X-Codex-Server-Id": codexIDForm, codexNameHeader: codexTextForm, "X-Codex-Protocol-Version": regexp.MustCompile(`^3$`),
	"X-Codex-Subscribe-Cursor": codexTextForm, websocketKey: codexTextForm, websocketVersion: regexp.MustCompile(`^13$`)}

var errCodexRemote = errors.New("a remote control request that Codex doesn't make")

// keep returns the headers of source that a request may carry.
func (allowed codexHeaders) keep(source http.Header) (http.Header, error) {
	kept := http.Header{}
	for name, form := range allowed {
		values := source.Values(name)
		if len(values) == 0 {
			continue
		}
		if len(values) != 1 || !form.MatchString(values[0]) {
			return nil, errCodexRemote
		}
		kept.Set(name, values[0])
	}
	if kept.Get(codexCredentialHeader) == "" {
		return nil, errCodexRemote
	}
	return kept, nil
}

// codexEnroll makes a device of the session in the account's list. Its name is
// the session's own, so an agent can't add a device that passes for another of
// the person's machines.
type codexEnroll struct {
	Name         string `json:"name"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Version      string `json:"app_server_version"`
	Installation string `json:"installation_id"`
}

func (q *codexEnroll) valid(name, installation string) bool {
	return name != "" && q.Name == name && q.OS == "linux" && codexArchForm.MatchString(q.Arch) &&
		codexVersionForm.MatchString(q.Version) && installation != "" && q.Installation == installation
}

// codexRefresh renews the device's token.
type codexRefresh struct {
	Server       string `json:"server_id"`
	Installation string `json:"installation_id"`
}

func (q *codexRefresh) valid(_, installation string) bool {
	return codexIDForm.MatchString(q.Server) && installation != "" && q.Installation == installation
}

// codexPair makes a pairing code for the device that its token names.
type codexPair struct {
	Manual bool `json:"manual_code"`
}

func (q *codexPair) valid(string, string) bool { return q.Manual }

type codexRemoteBody interface {
	// valid: name is the session's host name, and installation what the
	// request's header says.
	valid(name, installation string) bool
}

// codexRemoteRoute is a request that forwards only the headers in headers and a
// body with exactly the fields of the type that body returns. The body is
// written again from them, so OpenAI can't read it differently.
func codexRemoteRoute(path string, headers codexHeaders, perVisit int, body func() codexRemoteBody) RemoteRoute {
	narrow := func(remoteName string, header http.Header, sent io.Reader) (http.Header, []byte, error) {
		kept, err := headers.keep(header)
		if err != nil {
			return nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(sent, maxCodexRemoteBody+1))
		if err != nil || len(data) > maxCodexRemoteBody {
			return nil, nil, errCodexRemote
		}
		fields := body()
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.DisallowUnknownFields()
		if decoder.Decode(fields) != nil || decoder.Decode(new(any)) != io.EOF ||
			!fields.valid(harness.RemoteHostname(harness.NativeCodex, remoteName), kept.Get(codexInstallationHeader)) {
			return nil, nil, errCodexRemote
		}
		kept.Set(contentTypeHeader, jsonMediaType)
		data, err = json.Marshal(fields)
		return kept, data, err
	}
	return RemoteRoute{Path: regexp.MustCompile(`^` + codexRemotePath + path + `$`), Methods: []string{http.MethodPost}, Narrow: narrow, PerVisit: perVisit}
}

// codexRelayRequest is the header of the WebSocket's request. Codex repeats
// the device's name in it, which must be the session's own too.
func codexRelayRequest(remoteName string, header http.Header) (http.Header, error) {
	kept, err := codexRelayHeaders.keep(header)
	if err != nil {
		return nil, err
	}
	name, err := base64.StdEncoding.DecodeString(kept.Get(codexNameHeader))
	if own := harness.RemoteHostname(harness.NativeCodex, remoteName); err != nil || own == "" || string(name) != own {
		return nil, errCodexRemote
	}
	for _, required := range []string{"X-Codex-Server-Id", "X-Codex-Protocol-Version", codexInstallationHeader} {
		if kept.Get(required) == "" {
			return nil, errCodexRemote
		}
	}
	return kept, nil
}
