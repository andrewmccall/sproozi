package gateway_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

const (
	providerAuthority = "provider.test:443"
	otherAuthority    = "other.test:443"
	leakedCredential  = "sk-ant-oat01-workload-own-credential"
)

func leakGrant(uid string) *gateway.ExecutionGrant {
	return &gateway.ExecutionGrant{Policy: gateway.PolicySnapshot{Name: fixturePolicyName},
		Execution: gateway.Reference{Backend: gateway.BackendKubernetes, UID: uid},
		Template:  gateway.TemplateSnapshot{Name: fixtureTemplateName}}
}

// leakRoutes serves a provider route that carries the workload's own
// credential and another route that records what reached it.
func leakRoutes(received *bytes.Buffer, readErr *error) gateway.Dispatcher {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return gateway.Dispatcher{
		providerAuthority: {Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: true},
		otherAuthority: {Admission: gateway.AdmitSelected, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, *readErr = io.Copy(received, r.Body)
			w.WriteHeader(http.StatusNoContent)
		})},
	}
}

func leakRequest(uid, url string, body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, url, body)
	return r.WithContext(gateway.WithIdentity(r.Context(), leakGrant(uid)))
}

func observe(t *testing.T, guard *gateway.LeakGuard, uid string) {
	t.Helper()
	r := leakRequest(uid, "https://provider.test/v1/messages", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+leakedCredential)
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, r)
	if response.Code != http.StatusNoContent {
		t.Fatalf("provider route with the workload credential: status=%d", response.Code)
	}
}

func TestLeakGuardRefusesTheRunsCredentialOnOtherRoutes(t *testing.T) {
	for name, place := range map[string]func(*http.Request){
		"header": func(r *http.Request) { r.Header.Set("X-Note", "token="+leakedCredential) },
		"query":  func(r *http.Request) { r.URL.RawQuery = "q=" + leakedCredential },
	} {
		t.Run(name, func(t *testing.T) {
			var received bytes.Buffer
			var readErr error
			guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), nil)
			observe(t, guard, fixtureExecutionUID)
			r := leakRequest(fixtureExecutionUID, "https://other.test/issues", strings.NewReader("plain"))
			place(r)
			response := httptest.NewRecorder()
			guard.ServeHTTP(response, r)
			assertDenial(t, response, http.StatusForbidden, "permission_error", "credential_leak_denied", "provider credential")
			if received.Len() != 0 {
				t.Fatalf("refused request reached the route: %q", received.String())
			}
		})
	}
}

func TestLeakGuardNeverForwardsACompleteCredentialInABody(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), nil)
	observe(t, guard, fixtureExecutionUID)
	// A slow body splits the credential across reads.
	body := io.MultiReader(strings.NewReader(strings.Repeat("a", 40000)+"PR body: "+leakedCredential[:10]),
		strings.NewReader(leakedCredential[10:]+" trailing"))
	guard.ServeHTTP(httptest.NewRecorder(), leakRequest(fixtureExecutionUID, "https://other.test/pulls", body))
	if !errors.Is(readErr, gateway.ErrCredentialLeak) {
		t.Fatalf("body read error = %v, want ErrCredentialLeak", readErr)
	}
	if strings.Contains(received.String(), leakedCredential) {
		t.Fatal("the complete credential reached the route")
	}
}

func TestLeakGuardPassesOrdinaryTrafficAndOtherRuns(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), nil)
	observe(t, guard, fixtureExecutionUID)
	payload := strings.Repeat("ordinary body ", 5000)
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, leakRequest(fixtureExecutionUID, "https://other.test/pulls", strings.NewReader(payload)))
	if response.Code != http.StatusNoContent || readErr != nil || received.String() != payload {
		t.Fatalf("ordinary body: status=%d err=%v received %d of %d bytes", response.Code, readErr, received.Len(), len(payload))
	}
	// Another run never sent this credential, so it isn't watched for it.
	received.Reset()
	response = httptest.NewRecorder()
	guard.ServeHTTP(response, leakRequest("other-run", "https://other.test/pulls", strings.NewReader(leakedCredential)))
	if response.Code != http.StatusNoContent || received.String() != leakedCredential {
		t.Fatalf("other run: status=%d received=%q", response.Code, received.String())
	}
}

func TestLeakGuardForgetsCredentialsAfterTheirLifetime(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	now := time.Unix(1_800_000_000, 0)
	guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), func() time.Time { return now })
	observe(t, guard, fixtureExecutionUID)
	if guard.Watched(fixtureExecutionUID) != 1 {
		t.Fatal("the provider credential was not watched")
	}
	now = now.Add(gateway.DefaultCredentialLifetime + time.Second)
	observe(t, guard, "later-run")
	if guard.Watched(fixtureExecutionUID) != 0 {
		t.Fatal("an expired run's credential is still held")
	}
}

func TestLeakGuardIgnoresShortCredentials(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), nil)
	r := leakRequest(fixtureExecutionUID, "https://provider.test/v1/messages", strings.NewReader("{}"))
	r.Header.Set("X-Api-Key", "short")
	guard.ServeHTTP(httptest.NewRecorder(), r)
	if guard.Watched(fixtureExecutionUID) != 0 {
		t.Fatal("a short value would refuse ordinary text")
	}
}

// A path route keeps its own credential: Copilot's GitHub token on
// /copilot_internal/ is refused on the same host's other paths, such as a pull
// request body on api.github.com.
func TestLeakGuardScopesACredentialToItsPathRoute(t *testing.T) {
	var received bytes.Buffer
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(&received, r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	routes := gateway.Dispatcher{"api.github.test:443": {Admission: gateway.AdmitSelected, Handler: ok, Paths: []gateway.PathRoute{
		{Prefix: "/copilot_internal/", Route: gateway.Route{Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: true}}}}}
	guard := gateway.NewLeakGuard(routes, nil)
	r := leakRequest(fixtureExecutionUID, "https://api.github.test/copilot_internal/user", nil)
	r.Header.Set("Authorization", "Bearer "+leakedCredential)
	guard.ServeHTTP(httptest.NewRecorder(), r)
	if !guard.ForwardsCredential("api.github.test:443", "/copilot_internal/user") ||
		guard.ForwardsCredential("api.github.test:443", "/repos/o/r/pulls") ||
		guard.ForwardsCredential("api.github.test:443", "/copilot_internal/../repos/o/r/pulls") {
		t.Fatal("credential forwarding isn't scoped to the clean path route")
	}
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, leakRequest(fixtureExecutionUID, "https://api.github.test/repos/o/r/pulls",
		strings.NewReader(`{"body":"`+leakedCredential+`"}`)))
	if strings.Contains(received.String(), leakedCredential) {
		t.Fatal("the path route's credential reached the host's other route")
	}
}

// presentCredential sends credential on the provider route and returns the
// reply.
func presentCredential(guard *gateway.LeakGuard, credential string) *httptest.ResponseRecorder {
	r := leakRequest(fixtureExecutionUID, "https://provider.test/v1/messages", strings.NewReader("{}"))
	r.Header.Set("X-Api-Key", credential)
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, r)
	return response
}

// A workload choosing a new value for every request cannot grow the gateway's
// memory: the guard holds at most MaxWatchedCredentials for the run and
// refuses each value past it.
func TestLeakGuardHoldsAtMostTheCapOfCredentialsForARun(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(leakRoutes(&received, &readErr), nil)
	const requests = 2000
	refused := 0
	for i := range requests {
		if presentCredential(guard, fmt.Sprintf("workload-chosen-%08d", i)).Code == http.StatusForbidden {
			refused++
		}
	}
	if watched := guard.Watched(fixtureExecutionUID); watched != gateway.MaxWatchedCredentials ||
		refused != requests-gateway.MaxWatchedCredentials {
		t.Fatalf("after %d distinct values the guard holds %d and refused %d, want %d held",
			requests, watched, refused, gateway.MaxWatchedCredentials)
	}
}

// capRoutes serves a forwarding route and another route, both recording to
// events.
func capRoutes(events *recordedEvents) gateway.Dispatcher {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	return gateway.Dispatcher{
		providerAuthority: {Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: true, AuditLogger: events},
		otherAuthority:    {Admission: gateway.AdmitSelected, Handler: ok, AuditLogger: events},
	}
}

func sendOther(guard *gateway.LeakGuard, note string) *httptest.ResponseRecorder {
	r := leakRequest(fixtureExecutionUID, "https://other.test/issues", strings.NewReader("plain"))
	if note != "" {
		r.Header.Set("X-Note", "token="+note)
	}
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, r)
	return response
}

// At the cap the guard's promise holds: a remembered value still works on its
// route and is still refused elsewhere. A new value is refused before it is
// stored, and from then on the run is refused on every other route, whether
// or not the request carries that value, since the guard could not recognize
// it. Each refusal is recorded without the value.
func TestLeakGuardPastTheCapRefusesTheRunEverywhereElse(t *testing.T) {
	events := &recordedEvents{}
	guard := gateway.NewLeakGuard(capRoutes(events), nil)
	if code := presentCredential(guard, leakedCredential).Code; code != http.StatusNoContent {
		t.Fatalf("first credential: status %d", code)
	}
	for i := 1; i < gateway.MaxWatchedCredentials; i++ {
		if code := presentCredential(guard, fmt.Sprintf("refreshed-sign-in-%08d", i)).Code; code != http.StatusNoContent {
			t.Fatalf("credential %d of %d: status %d", i+1, gateway.MaxWatchedCredentials, code)
		}
	}
	assertDenial(t, sendOther(guard, leakedCredential), http.StatusForbidden, "permission_error",
		"credential_leak_denied", "provider credential")
	if code := sendOther(guard, "").Code; code != http.StatusNoContent {
		t.Fatalf("an ordinary request at the cap: status %d", code)
	}
	events.taken()

	const fresh = "sk-ant-oat01-one-value-past-the-cap"
	assertDenial(t, presentCredential(guard, fresh), http.StatusForbidden, "permission_error",
		"credential_limit_reached", fmt.Sprint(gateway.MaxWatchedCredentials), "start a new run")
	if watched := guard.Watched(fixtureExecutionUID); watched != gateway.MaxWatchedCredentials {
		t.Fatalf("the refused value was stored: %d held", watched)
	}
	for name, note := range map[string]string{"the unrecorded value": fresh, "nothing": "", "a remembered value": leakedCredential} {
		assertDenial(t, sendOther(guard, note), http.StatusForbidden, "permission_error", "credential_limit_reached",
			"start a new run")
		t.Logf("another route carrying %s: refused", name)
	}
	if code := presentCredential(guard, leakedCredential).Code; code != http.StatusNoContent {
		t.Fatalf("a remembered credential on its route after the cap: status %d", code)
	}
	var refusals int
	for _, e := range events.taken() {
		line, _ := json.Marshal(e)
		if strings.Contains(string(line), fresh) || strings.Contains(string(line), leakedCredential) {
			t.Fatalf("record carries a credential: %s", line)
		}
		if !e.Allowed && e.Outcome == audit.RefusedPolicy && strings.Contains(e.DenyReason, "start a new run") {
			refusals++
		}
	}
	if refusals != 4 {
		t.Fatalf("%d refusals recorded, want 4", refusals)
	}
}

// Every credential a forwarding route sends upstream is remembered: each
// X-Api-Key value and each Authorization value, whatever its scheme. One too
// long to hold refuses the run as one past the cap does.
func TestLeakGuardRemembersEveryForwardedCredential(t *testing.T) {
	guard := gateway.NewLeakGuard(capRoutes(&recordedEvents{}), nil)
	values := []string{"sk-ant-api03-first-key-value", "sk-ant-api03-second-key-value",
		"bearer-sign-in-value-0123456789", "basic-credential-value-0123456789"}
	r := leakRequest(fixtureExecutionUID, "https://provider.test/v1/messages", strings.NewReader("{}"))
	r.Header.Add("X-Api-Key", values[0])
	r.Header.Add("X-Api-Key", values[1])
	r.Header.Add("Authorization", "Bearer "+values[2])
	r.Header.Add("Authorization", "Basic "+values[3])
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, r)
	if response.Code != http.StatusNoContent || guard.Watched(fixtureExecutionUID) != len(values) {
		t.Fatalf("status %d, %d of %d values remembered", response.Code, guard.Watched(fixtureExecutionUID), len(values))
	}
	for _, value := range values {
		assertDenial(t, sendOther(guard, value), http.StatusForbidden, "permission_error", "credential_leak_denied")
	}

	long := strings.Repeat("k", gateway.MaxWatchedCredentialBytes+1)
	assertDenial(t, presentCredential(guard, long), http.StatusForbidden, "permission_error", "credential_limit_reached")
	if guard.Watched(fixtureExecutionUID) != len(values) {
		t.Fatal("the over-long value was stored")
	}
	assertDenial(t, sendOther(guard, ""), http.StatusForbidden, "permission_error", "credential_limit_reached")
}

// A run's credentials are released at the end of its lifetime even when the
// gateway sees no other traffic.
func TestLeakGuardReleasesARunWithoutOtherTraffic(t *testing.T) {
	guard := gateway.NewLeakGuard(capRoutes(&recordedEvents{}), nil)
	grant := leakGrant(fixtureExecutionUID)
	grant.Policy.Spec.MaxExecutionDuration.Duration = 20 * time.Millisecond
	r := httptest.NewRequest(http.MethodPost, "https://provider.test/v1/messages", strings.NewReader("{}"))
	r.Header.Set("X-Api-Key", leakedCredential)
	guard.ServeHTTP(httptest.NewRecorder(), r.WithContext(gateway.WithIdentity(r.Context(), grant)))
	deadline := time.Now().Add(5 * time.Second)
	for gateway.HeldRuns(guard) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still held after their lifetime", gateway.HeldRuns(guard))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
