package model

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/andrewmccall/sproozi/internal/harness"
)

const (
	// maxCodexRemoteBody bounds one of Codex's remote-control requests, which
	// hold a few short fields.
	maxCodexRemoteBody = 4 << 10
	// maxCodexUsageBody bounds one that asks what conversations cost.
	maxCodexUsageBody = 1 << 20
	// maxCodexEnrolments bounds the devices one visit adds to the account.
	// Codex enrols once, and again only if OpenAI no longer knows the device.
	maxCodexEnrolments = 8
)

const (
	credentialHeader        = "Authorization"
	codexInstallationHeader = "X-Codex-Installation-Id"
	codexNameHeader         = "X-Codex-Name"
)

// codexRoutes are the requests that Codex 0.178.0 makes on chatgpt.com for a
// person who signed in, beside the model, its start (chatgpt_backend.go) and
// the relay (remote_relay.go). Read them from its source again when the
// pinned version changes. Left out, whatever the setting: a request that
// starts work in the cloud or on another machine, controls or removes another
// device, changes the account, its billing or what it shares, or makes a
// credential.
var codexRoutes = []RemoteRoute{
	// Remote control: its device, its pairing codes and the phones paired with
	// a device.
	{Path: codexPath(`/remote/control/server/enroll`), Methods: post, Headers: codexHostHeaders, Body: codexEnroll,
		MaxBody: maxCodexRemoteBody, Own: codexOwnDevice, PerVisit: maxCodexEnrolments},
	{Path: codexPath(`/remote/control/server/refresh`), Methods: post, Headers: codexHostHeaders, Body: codexRefresh,
		MaxBody: maxCodexRemoteBody, Own: codexOwnDevice},
	{Path: codexPath(`/remote/control/server/pair`), Methods: post, Headers: codexPairHeaders, Body: codexPair,
		MaxBody: maxCodexRemoteBody},
	{Path: codexPath(`/remote/control/server/pair/status`), Methods: post, Headers: codexPairHeaders, Body: codexPairStatus,
		MaxBody: maxCodexRemoteBody},
	{Path: codexPath(`/remote/control/environments/[A-Za-z0-9_-]{1,128}/clients`), Methods: get, Query: codexClientsQuery},

	// The account: its limits, use and profile, and its workspace's messages.
	{Path: codexPath(`/usage`), Methods: get, Ordinary: true, Account: true},
	{Path: codexPath(`/rate-limit-reset-credits`), Methods: get, Ordinary: true, Account: true},
	{Path: codexPath(`/profiles/me`), Methods: get, Ordinary: true, Account: true},
	{Path: codexPath(`/workspace-messages`), Methods: get, Ordinary: true, Account: true},
	{Path: codexPath(`/security-setup`), Methods: get, Ordinary: true, Account: true},
	{Path: codexPath(`/usage/plan_limit_history`), Methods: get, Ordinary: true, Account: true, Query: codexHistoryQuery},
	{Path: codexPath(`/usage/(?:daily-token-usage-breakdown|credit-usage-events|daily-workspace-user-(?:token-usage-breakdown|credit-usage))`),
		Methods: get, Ordinary: true, Account: true, Query: codexReportQuery},
	{Path: codexPath(`/analytics/daily-(?:workspace-usage-counts|plugin-usage-metrics|skill-usage-metrics)`),
		Methods: get, Ordinary: true, Account: true, Query: codexReportQuery},

	// What its conversations used. These only read.
	{Path: codexPath(`/usage/thread_usage/query`), Methods: post, Ordinary: true, Account: true, Body: codexThreadUsage,
		MaxBody: maxCodexUsageBody},
	{Path: codexPath(`/usage/thread_usage/query_v2`), Methods: post, Ordinary: true, Account: true, Body: codexTaskUsage,
		MaxBody: maxCodexUsageBody},
	{Path: codexPath(`/usage/thread-estimates/query`), Methods: post, Ordinary: true, Account: true, Body: codexTurnCosts,
		MaxBody: maxCodexUsageBody},
}

var (
	get  = []string{http.MethodGet}
	post = []string{http.MethodPost}
)

func codexPath(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`^/backend-api/wham` + pattern + `$`)
}

// The forms of the values in these requests. OpenAI's own IDs are opaque, so
// only their size is bounded.
const (
	codexID     = `[!-~]{1,128}`
	codexText   = `[ -~]{1,512}`
	codexThread = `[ -~]{1,512}`
	codexBearer = `Bearer [!-~]+`
)

func whole(pattern string) *regexp.Regexp { return regexp.MustCompile(`^(?:` + pattern + `)$`) }

var codexPairHeaders = remoteHeaders{credentialHeader: whole(codexBearer), originatorHeader: whole(codexText),
	userAgentHeader: whole(codexText), contentTypeHeader: whole(`application/json`)}

// codexHostHeaders name the account and, for some, where its data may be.
var codexHostHeaders = remoteHeaders{credentialHeader: whole(codexBearer), originatorHeader: whole(codexText),
	userAgentHeader: whole(codexText), contentTypeHeader: whole(`application/json`), "Chatgpt-Account-Id": whole(codexID), codexInstallationHeader: whole(remoteUUID),
	"X-Openai-Fedramp": whole(`true`), "X-Openai-Internal-Codex-Residency": whole(`us`)}

var codexRelayHeaders = remoteHeaders{credentialHeader: whole(codexBearer), codexInstallationHeader: whole(remoteUUID),
	"X-Codex-Server-Id": whole(codexID), codexNameHeader: whole(codexText), "X-Codex-Protocol-Version": whole(`3`),
	"X-Codex-Subscribe-Cursor": whole(codexText), websocketKey: whole(codexText), websocketVersion: whole(`13`)}

var (
	codexClientsQuery = map[string]*regexp.Regexp{"cursor": whole(codexText), "limit": whole(`[1-9][0-9]?|100`), "order": whole(`asc|desc`)}
	codexHistoryQuery = map[string]*regexp.Regexp{"days": whole(`7`)}
	codexReportQuery  = map[string]*regexp.Regexp{"start_date": whole(codexDate), "end_date": whole(codexDate), "group_by": whole(`day`),
		"breakdown": whole(`product|model|speed|reasoning_effort`), "breakdown_by": whole(`model`), "modes": whole(`codex(?:&work)?`),
		"workspace_user": whole(`true`), "top_plugin_limit": whole(codexTop), "top_skill_limit": whole(codexTop)}
)

const (
	codexDate = `20[0-9]{2}-[01][0-9]-[0-3][0-9]`
	codexTop  = `[1-9][0-9]{0,2}`
)

const codexInstallationField, codexServerField = "installation_id", "server_id"

// codexEnroll makes a device of the session in the account's list.
var codexEnroll = remoteRebuilt(map[string]remoteField{
	"name": remoteText(codexText), "os": remoteValue(`"linux"`), "arch": remoteText(`x86_64|aarch64`),
	"app_server_version": remoteText(`[0-9A-Za-z.+-]{1,32}`), codexInstallationField: remoteID}, nil)

// codexRefresh renews the device's token.
var codexRefresh = remoteRebuilt(map[string]remoteField{codexServerField: remoteText(codexID), codexInstallationField: remoteID}, nil)

// codexPair makes a pairing code for the device that its token names.
var codexPair = remoteRebuilt(map[string]remoteField{"manual_code": remoteBool}, nil)

// codexPairStatus asks whether a phone has used one of the two codes.
func codexPairStatus(session string, body []byte) ([]byte, error) {
	for _, code := range []string{"pairing_code", "manual_pairing_code"} {
		if sent, err := remoteRebuilt(map[string]remoteField{code: remoteText(codexText)}, nil)(session, body); err == nil {
			return sent, nil
		}
	}
	return nil, errRemoteShape
}

var (
	codexThreadUsage = remoteRebuilt(map[string]remoteField{"thread_ids": remoteList(100, remoteText(codexThread))}, nil)
	codexTaskUsage   = remoteRebuilt(map[string]remoteField{"threads": remoteList(100, remoteFixed(map[string]remoteField{
		"thread_id": remoteText(codexThread), "created_at": remoteMaybe(remoteText(codexText)),
		"descendant_thread_ids": remoteMaybe(remoteList(1000, remoteText(codexThread)))}))}, nil)
	codexTurnCosts = remoteRebuilt(map[string]remoteField{"include_settled_response_ids": remoteValue("true"),
		"threads": remoteList(100, remoteFixed(map[string]remoteField{"thread_id": remoteText(codexThread),
			"turn_ids": remoteList(100, remoteText(codexThread))}))}, nil)
)

// codexOwnDevice reports whether the request is for the session's own device:
// the one of the installation that its header names and, where it gives a name,
// with the session's host name. So an agent can't add a device that passes for
// another of the person's machines.
func codexOwnDevice(remoteName string, header http.Header, body []byte) bool {
	var device struct {
		Name         *string `json:"name"`
		Installation string  `json:"installation_id"`
	}
	if json.Unmarshal(body, &device) != nil || device.Installation != header.Get(codexInstallationHeader) {
		return false
	}
	own := harness.RemoteHostname(harness.NativeCodex, remoteName)
	return device.Name == nil || own != "" && *device.Name == own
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
		return nil, errRemoteShape
	}
	for _, required := range []string{"X-Codex-Server-Id", "X-Codex-Protocol-Version", codexInstallationHeader} {
		if kept.Get(required) == "" {
			return nil, errRemoteShape
		}
	}
	return kept, nil
}
