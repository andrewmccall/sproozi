package gateway_test

import (
	"bytes"
	"encoding/base64"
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
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	providerAuthority = "provider.test:443"
	otherAuthority    = "other.test:443"
	leakedCredential  = "sk-ant-oat01-workload-own-credential"
	// fixtureProvider names the provider whose credential providerAuthority
	// forwards.
	fixtureProvider = "fixture-provider"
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
		providerAuthority: {Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: fixtureProvider},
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
		{Prefix: "/copilot_internal/", Route: gateway.Route{Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: fixtureProvider}}}}}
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

// A WebSocket may be served on the one exact path that a route names.
func TestLeakGuardServesAnUpgradeOnOneExactPath(t *testing.T) {
	guard := gateway.NewLeakGuard(gateway.Dispatcher{
		providerAuthority: {Admission: gateway.AdmitSelected, Handler: http.NotFoundHandler(), UpgradePath: "/relay"},
		otherAuthority:    {Admission: gateway.AdmitSelected, Handler: http.NotFoundHandler()}}, nil)
	for target, want := range map[[2]string]bool{{providerAuthority, "/relay"}: true, {providerAuthority, "/relay/"}: false,
		{providerAuthority, "/relay/more"}: false, {providerAuthority, "/v1/messages"}: false, {providerAuthority, ""}: false,
		{otherAuthority, "/relay"}: false, {otherAuthority, ""}: false, {"unknown.test:443", "/relay"}: false} {
		if guard.Upgrades(target[0], target[1]) != want {
			t.Errorf("%s%s: want %t", target[0], target[1], want)
		}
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
		providerAuthority: {Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: fixtureProvider, AuditLogger: events},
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
	if !testutil.Eventually(30*time.Second, func() bool { return gateway.HeldRuns(guard) == 0 }) {
		t.Fatalf("%d runs still held after their lifetime", gateway.HeldRuns(guard))
	}
}

const (
	secondProviderAuthority = "second-provider.test:443"
	// planAuthority is another model authority of fixtureProvider, and
	// sharedAuthority a host another capability owns where fixtureProvider
	// has account routes, as Copilot has on api.github.com.
	planAuthority   = "plan.provider.test:443"
	sharedAuthority = "shared.test:443"
)

// twoProviderRoutes serves fixtureProvider's forwarding routes on three
// authorities, one a path route of sharedAuthority, and another provider's
// forwarding route, which records what reached it and the error its body
// read ended with.
func twoProviderRoutes(events *recordedEvents, received *bytes.Buffer, readErr *error) gateway.Dispatcher {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	forwarding := gateway.Route{Admission: gateway.AdmitSelected, Handler: ok, ProviderCredential: fixtureProvider,
		AuditLogger: events}
	return gateway.Dispatcher{
		providerAuthority: forwarding,
		planAuthority:     forwarding,
		sharedAuthority: {Admission: gateway.AdmitSelected, Handler: ok, AuditLogger: events,
			Paths: []gateway.PathRoute{{Prefix: "/account/", Route: forwarding}}},
		secondProviderAuthority: {Admission: gateway.AdmitSelected, ProviderCredential: "second-provider", AuditLogger: events,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, values := range r.Header {
					received.WriteString(strings.Join(values, " "))
				}
				_, *readErr = io.Copy(received, r.Body)
				w.WriteHeader(http.StatusNoContent)
			})},
	}
}

// sendWith sends credential to url, as the route's own credential.
func sendWith(guard *gateway.LeakGuard, url, credential string) *httptest.ResponseRecorder {
	r := leakRequest(fixtureExecutionUID, url, strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+credential)
	response := httptest.NewRecorder()
	guard.ServeHTTP(response, r)
	return response
}

// A provider's credential passes on each of its forwarding routes, whichever
// it was first sent to, and is refused on the host it shares with another
// capability.
func TestLeakGuardPassesAProvidersCredentialOnEachOfItsRoutes(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(twoProviderRoutes(&recordedEvents{}, &received, &readErr), nil)
	for _, url := range []string{"https://plan.provider.test/v1/messages", "https://shared.test/account/user",
		"https://provider.test/v1/messages", "https://plan.provider.test/v1/messages"} {
		if code := sendWith(guard, url, leakedCredential).Code; code != http.StatusNoContent {
			t.Fatalf("the provider's own credential at %s: status %d", url, code)
		}
	}
	if watched := guard.Watched(fixtureExecutionUID); watched != 1 {
		t.Fatalf("%d credentials remembered, want 1", watched)
	}
	assertDenial(t, sendWith(guard, "https://shared.test/repos/o/r/pulls", leakedCredential), http.StatusForbidden,
		"permission_error", "credential_leak_denied")
}

// A value first sent to a provider's forwarding route is remembered as that
// provider's, so every other provider's route refuses it.
func TestLeakGuardRemembersAFirstValueForItsRoutesProvider(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(twoProviderRoutes(&recordedEvents{}, &received, &readErr), nil)
	if code := sendWith(guard, "https://second-provider.test/v1/messages", leakedCredential).Code; code != http.StatusNoContent {
		t.Fatalf("a first value on the second provider's route: status %d", code)
	}
	if watched := guard.Watched(fixtureExecutionUID); watched != 1 {
		t.Fatalf("%d credentials remembered, want 1", watched)
	}
	for _, url := range []string{"https://provider.test/v1/messages", "https://shared.test/account/user"} {
		assertDenial(t, sendWith(guard, url, leakedCredential), http.StatusForbidden, "permission_error",
			"credential_leak_denied")
	}
	if code := sendWith(guard, "https://second-provider.test/v1/messages", leakedCredential).Code; code != http.StatusNoContent {
		t.Fatalf("the second provider's own value after the refusals: status %d", code)
	}
}

// Past the cap, a provider's remembered values keep working on its routes,
// another provider's are refused there as a leak, and a new value is refused.
func TestLeakGuardPastTheCapKeepsEachProvidersValuesToIt(t *testing.T) {
	var received bytes.Buffer
	var readErr error
	guard := gateway.NewLeakGuard(twoProviderRoutes(&recordedEvents{}, &received, &readErr), nil)
	if code := sendWith(guard, "https://second-provider.test/v1/messages", "second-provider-own-credential").Code; code != http.StatusNoContent {
		t.Fatalf("the second provider's value: status %d", code)
	}
	for i := 1; i <= gateway.MaxWatchedCredentials; i++ {
		presentCredential(guard, fmt.Sprintf("first-provider-value-%08d", i))
	}
	if watched := guard.Watched(fixtureExecutionUID); watched != gateway.MaxWatchedCredentials {
		t.Fatalf("%d credentials remembered, want the cap", watched)
	}
	if code := sendWith(guard, "https://second-provider.test/v1/messages", "second-provider-own-credential").Code; code != http.StatusNoContent {
		t.Fatalf("a remembered value on its provider's route past the cap: status %d", code)
	}
	if code := sendWith(guard, "https://plan.provider.test/v1/messages", "first-provider-value-00000001").Code; code != http.StatusNoContent {
		t.Fatalf("a remembered value on another route of its provider past the cap: status %d", code)
	}
	assertDenial(t, sendWith(guard, "https://second-provider.test/v1/messages", "first-provider-value-00000001"),
		http.StatusForbidden, "permission_error", "credential_leak_denied")
	assertDenial(t, sendWith(guard, "https://second-provider.test/v1/messages", "second-provider-new-credential"),
		http.StatusForbidden, "permission_error", "credential_limit_reached", "start a new run")
}

// A credential the run presented to one provider is refused on another
// provider's forwarding route, as that provider's credential or in the body.
func TestLeakGuardRefusesACredentialOnAnotherProvidersForwardingRoute(t *testing.T) {
	t.Run("credential header", func(t *testing.T) {
		events := &recordedEvents{}
		var received bytes.Buffer
		var readErr error
		guard := gateway.NewLeakGuard(twoProviderRoutes(events, &received, &readErr), nil)
		observe(t, guard, fixtureExecutionUID)
		r := leakRequest(fixtureExecutionUID, "https://second-provider.test/v1/messages", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+leakedCredential)
		response := httptest.NewRecorder()
		guard.ServeHTTP(response, r)
		assertDenial(t, response, http.StatusForbidden, "permission_error", "credential_leak_denied", "provider credential")
		if strings.Contains(received.String(), leakedCredential) {
			t.Fatal("the first provider's credential reached the second provider's route")
		}
		if strings.Contains(response.Body.String(), leakedCredential) {
			t.Fatalf("the refusal echoes the credential: %s", response.Body)
		}
		assertLeakRefusalRecorded(t, events)
		if guard.Watched(fixtureExecutionUID) != 1 {
			t.Fatal("the refused value was remembered again")
		}
	})
	t.Run("body", func(t *testing.T) {
		events := &recordedEvents{}
		var received bytes.Buffer
		var readErr error
		guard := gateway.NewLeakGuard(twoProviderRoutes(events, &received, &readErr), nil)
		observe(t, guard, fixtureExecutionUID)
		r := leakRequest(fixtureExecutionUID, "https://second-provider.test/v1/messages",
			strings.NewReader(`{"input":"`+leakedCredential+`"}`))
		r.Header.Set("Authorization", "Bearer second-provider-own-credential")
		guard.ServeHTTP(httptest.NewRecorder(), r)
		if !errors.Is(readErr, gateway.ErrCredentialLeak) {
			t.Fatalf("body read error = %v, want ErrCredentialLeak", readErr)
		}
		if strings.Contains(received.String(), leakedCredential) {
			t.Fatal("the first provider's credential reached the second provider's route")
		}
	})
}

// assertLeakRefusalRecorded checks one refusal was recorded, without the
// credential.
func assertLeakRefusalRecorded(t *testing.T, events *recordedEvents) {
	t.Helper()
	var refusals int
	for _, e := range events.taken() {
		line, _ := json.Marshal(e)
		if strings.Contains(string(line), leakedCredential) {
			t.Fatalf("record carries the credential: %s", line)
		}
		if !e.Allowed && e.Outcome == audit.RefusedPolicy && strings.Contains(e.DenyReason, "provider credential") {
			refusals++
		}
	}
	if refusals != 1 {
		t.Fatalf("%d refusals recorded, want 1", refusals)
	}
}

// fixtureJWT is a token with these claims and a signature that names it.
func fixtureJWT(claims, name string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"none"}`)) + "." + encode([]byte(claims)) + "." + name
}

// A long session gets a new token every hour or so. One whose own exp has
// passed works nowhere, so it makes room. Any other stays, and what stays is
// still refused elsewhere.
func TestLeakGuardMakesRoomOnlyFromTokensThatHaveEnded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := now
	guard := gateway.NewLeakGuard(capRoutes(&recordedEvents{}), func() time.Time { return clock })
	for i := range 10 * gateway.MaxWatchedCredentials {
		claims := fmt.Sprintf(`{"exp":%d}`, clock.Add(time.Hour).Unix())
		if code := presentCredential(guard, fixtureJWT(claims, fmt.Sprintf("hourly%08d", i))).Code; code != http.StatusNoContent {
			t.Fatalf("token %d: status %d", i, code)
		}
		clock = clock.Add(50 * time.Minute)
	}
	if code := sendOther(guard, "").Code; code != http.StatusNoContent {
		t.Fatalf("an ordinary request: status %d", code)
	}

	seconds := now.Unix()
	past := seconds - 3601
	for name, value := range map[string]string{
		"opaque":            leakedCredential,
		"not ended":         fixtureJWT(fmt.Sprintf(`{"exp":%d}`, seconds+60), "signature"),
		"within the margin": fixtureJWT(fmt.Sprintf(`{"exp":%d}`, seconds-3599), "signature"),
		"no exp":            fixtureJWT(`{"sub":"fixture"}`, "signature"),
		"a text exp":        fixtureJWT(fmt.Sprintf(`{"exp":"%d"}`, past), "signature"),
		"a fraction":        fixtureJWT(fmt.Sprintf(`{"exp":%d.5}`, past), "signature"),
		"a null exp":        fixtureJWT(`{"exp":null}`, "signature"),
		"zero":              fixtureJWT(`{"exp":0}`, "signature"),
		"cut short":         fixtureJWT(fmt.Sprintf(`{"exp":%d`, past), "signature"),
		"no signature":      fixtureJWT(fmt.Sprintf(`{"exp":%d}`, past), ""),
		"a fourth part":     fixtureJWT(fmt.Sprintf(`{"exp":%d}`, past), "signature.more"),
	} {
		guard = gateway.NewLeakGuard(capRoutes(&recordedEvents{}), func() time.Time { return now })
		presentCredential(guard, value)
		// Copies that claim to have ended don't end the real one.
		for i := range 2 * gateway.MaxWatchedCredentials {
			if code := presentCredential(guard, fixtureJWT(fmt.Sprintf(`{"exp":%d}`, past-int64(i)), "signature")).Code; code != http.StatusNoContent {
				t.Fatalf("%s: token %d: status %d", name, i, code)
			}
		}
		assertDenial(t, sendOther(guard, value), http.StatusForbidden, "permission_error", "credential_leak_denied")
	}
}
