package docker_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/harness"
)

const (
	codexBackend = "/backend-api"
	codexWham    = codexBackend + "/wham"
	codexDates   = "?start_date=2026-12-01&end_date=2026-12-19"
)

// codexAccountRequests are the requests that Codex 0.178.0 makes of the
// person's account in any session, as its source writes them.
var codexAccountRequests = map[string]string{
	"GET " + codexWham + "/usage":                                                                                                       "",
	"GET " + codexWham + "/rate-limit-reset-credits":                                                                                    "",
	"GET " + codexWham + "/profiles/me":                                                                                                 "",
	"GET " + codexWham + "/workspace-messages":                                                                                          "",
	"GET " + codexWham + "/security-setup":                                                                                              "",
	"GET " + codexWham + "/usage/plan_limit_history?days=7":                                                                             "",
	"GET " + codexWham + "/usage/credit-usage-events":                                                                                   "",
	"GET " + codexWham + "/usage/daily-token-usage-breakdown" + codexDates + "&group_by=day":                                            "",
	"GET " + codexWham + "/usage/daily-workspace-user-credit-usage" + codexDates + "&breakdown=product":                                 "",
	"GET " + codexWham + "/analytics/daily-workspace-usage-counts" + codexDates + "&group_by=day&workspace_user=true":                   "",
	"GET " + codexWham + "/analytics/daily-plugin-usage-metrics" + codexDates + "&group_by=day&workspace_user=true&top_plugin_limit=10": "",
	"GET " + codexWham + "/analytics/daily-skill-usage-metrics" + codexDates + "&group_by=day&workspace_user=true&top_skill_limit=6":    "",
	"GET " + codexWham + "/usage/daily-workspace-user-token-usage-breakdown" + codexDates +
		"&group_by=day&breakdown_by=model&modes=codex&modes=work": "",
	"POST " + codexWham + "/usage/thread_usage/query": `{"thread_ids":["` + observedNativeUUID + `"]}`,
	"POST " + codexWham + "/usage/thread_usage/query_v2": `{"threads":[{"thread_id":"` + observedNativeUUID +
		`","created_at":null,"descendant_thread_ids":[]},{"thread_id":"other","created_at":"2026-12-19T10:00:00+00:00","descendant_thread_ids":["child"]}]}`,
	"POST " + codexWham + "/usage/thread-estimates/query": `{"threads":[{"thread_id":"` + observedNativeUUID +
		`","turn_ids":["turn"]}],"include_settled_response_ids":true}`,
}

// codexStartRequests are the ones it can't start without.
var codexStartRequests = []string{"/codex/models?client_version=0.178.0", "/wham/accounts/check", "/wham/settings/user", "/wham/config/bundle"}

// ask makes a request of chatgpt.com, with more headers, and returns its status.
func (g *relayGateway) ask(t *testing.T, request, body string) int {
	t.Helper()
	sent := request + " HTTP/1.1\r\nHost: " + relayHost + "\r\nAuthorization: Bearer " + relayToken +
		"\r\nChatgpt-Account-Id: fixture-account\r\n"
	if body != "" {
		sent += "Content-Type: application/json\r\nContent-Length: " + fmt.Sprint(len(body)) + "\r\n"
	}
	connection, _, response := g.send(t, relayHost, sent+"\r\n"+body)
	_ = connection.Close()
	if response == nil {
		return 0
	}
	return response.StatusCode
}

// A Codex that a person signed in reads that person's account as it does on
// their machine, with and without remote control.
func TestCodexReadsThePersonsAccountByDefault(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.answers("not upgraded")
	for request, body := range codexAccountRequests {
		if status := g.ask(t, request, body); status != http.StatusOK {
			t.Errorf("%s answered %d", request, status)
			continue
		}
		reached := g.reached()
		last := reached[len(reached)-1]
		path, query, _ := strings.Cut(strings.TrimPrefix(request, last.Method+" "), "?")
		if last.URL.Path != path || len(last.URL.Query()) != strings.Count(query, "=")-strings.Count(query, "&modes=work") ||
			last.Header.Get("Authorization") != "Bearer "+relayToken || last.Header.Get("Chatgpt-Account-Id") != "fixture-account" {
			t.Errorf("%s reached the vendor as %s %s", request, last.Method, last.URL)
		}
	}
	for _, path := range codexStartRequests {
		if status := g.ask(t, "GET "+codexBackend+path, ""); status != http.StatusOK {
			t.Errorf("%s answered %d", path, status)
		}
	}
	for _, private := range []string{relayToken, observedNativeUUID, "2026-12-01", "fixture-account"} {
		if strings.Contains(g.logs.String(), private) {
			t.Errorf("the audit stream holds %q", private)
		}
	}
}

// Denying the account permission leaves Codex its start, its model and remote control.
func TestCodexAccountRequestsFollowTheSetting(t *testing.T) {
	g := newRelayGateway(t, 0, func(c *gatewaydocker.Config) { c.Permissions = nil })
	g.answers("not upgraded")
	g.set(t, true)
	for request, body := range codexAccountRequests {
		if status := g.ask(t, request, body); status != http.StatusForbidden {
			t.Errorf("%s answered %d", request, status)
		}
	}
	if len(g.reached()) != 0 {
		t.Errorf("%d requests reached the vendor", len(g.reached()))
	}
	for _, path := range append([]string{"/wham/remote/control/environments/env_e_1/clients?limit=20&order=desc"}, codexStartRequests...) {
		if status := g.ask(t, "GET "+codexBackend+path, ""); status != http.StatusOK {
			t.Errorf("%s answered %d", path, status)
		}
	}
}

// The phones paired with a device are part of remote control.
func TestCodexListsPairedPhonesOnlyWithRemoteControl(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.answers("not upgraded")
	list := "GET " + codexWham + "/remote/control/environments/env_e_1/clients"
	if status := g.ask(t, list, ""); status != http.StatusForbidden {
		t.Errorf("without remote control the list answered %d", status)
	}
	g.set(t, true)
	for query, want := range map[string]int{"": http.StatusOK, "?cursor=next&limit=100&order=asc": http.StatusOK,
		"?limit=101": harness.RemoteUnknownStatus, "?limit=1&limit=2": harness.RemoteUnknownStatus, "?user=other": harness.RemoteUnknownStatus} {
		if status := g.ask(t, list+query, ""); status != want {
			t.Errorf("%q answered %d, want %d", query, status, want)
		}
	}
}

// What starts work elsewhere, controls another device, changes the account or
// makes a credential is refused, and so is another form of a served request.
func TestCodexAccountRequestsAreExact(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.answers("not upgraded")
	g.set(t, true)
	for _, request := range []string{
		"POST /wham/tasks", "GET /wham/tasks/list", "GET /wham/environments", "POST /wham/rate-limit-reset-credits/consume",
		"POST /wham/accounts/send_add_credits_nudge_email", "PATCH /wham/settings/user", "PATCH /settings/account_user_setting",
		"POST /ps/plugins/example/install", "GET /ps/plugins/list", "POST /ps/mcp", "POST /files", "GET /connectors/directory/list",
		"POST /wham/accounts/switch-workspace-token", "POST /accounts/switch-workspace-token", "POST /codex/analytics-events/events",
		"GET /wham/remote/control/environments", "DELETE /wham/remote/control/environments/env_e_1/clients/phone",
		"GET /wham/remote/control/environments/env_e_1/clients/phone", "GET /wham/remote/control/environments/a/b/clients",
		"POST /wham/usage", "GET /wham/usage/", "GET /wham/usage?x=1", "GET /wham/%75sage", "GET /wham/usage/other", "GET /wham/profiles/other",
		"DELETE /wham/usage/thread_usage/query", "POST /wham/config/bundle", "GET /wham/config/bundle?x=1", "GET /conversations",
	} {
		method, path, _ := strings.Cut(request, " ")
		if status := g.ask(t, method+" "+codexBackend+path, ""); status != http.StatusForbidden {
			t.Errorf("%s answered %d", request, status)
		}
	}
	list := func(n int) string { return `"x"` + strings.Repeat(`,"x"`, n-1) }
	for request, body := range map[string]string{
		"GET /usage/plan_limit_history?days=70":                                       "",
		"GET /usage/credit-usage-events?user_id=other":                                "",
		"GET /usage/daily-token-usage-breakdown?start_date=2026-12-01'":               "",
		"GET /analytics/daily-skill-usage-metrics?workspace_user=false":               "",
		"GET /usage/daily-workspace-user-token-usage-breakdown?modes=work&modes=work": "",
		"POST /usage/thread_usage/query":                                              `{"thread_ids":[` + list(101) + `]}`,
		"POST /usage/thread_usage/query_v2":                                           `{"threads":[{"thread_id":"x","created_at":null,"descendant_thread_ids":[],"user":"y"}]}`,
		"POST /usage/thread-estimates/query":                                          `{"threads":[],"include_settled_response_ids":true}`,
	} {
		method, path, _ := strings.Cut(request, " ")
		if status := g.ask(t, method+" "+codexWham+path, body); status != harness.RemoteUnknownStatus {
			t.Errorf("%s answered %d", request, status)
		}
	}
	if reached := g.reached(); len(reached) != 0 {
		t.Errorf("%d refused requests reached the vendor", len(reached))
	}
}
