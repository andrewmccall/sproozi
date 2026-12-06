package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

func TestAccountingDistinguishesAbsentFromConsumed(t *testing.T) {
	ledger := budget.NewMemoryLedger()
	out, err := observeAccounting(result{Scenario: deniedScenario}, ledger)
	if err != nil || out.UnitsUsed != nil || out.ReservedUnits != nil || out.ToolUnitsUsed != nil {
		t.Fatalf("Denied work manufactured accounting: %+v %v", out, err)
	}
	for _, input := range []result{
		{Scenario: successScenario},
		{Scenario: deniedScenario, ModelRequests: 1},
		{Scenario: deniedScenario, ToolCalls: 1},
	} {
		if _, err := observeAccounting(input, ledger); err == nil {
			t.Fatalf("Accepted missing accounting after work: %+v", input)
		}
	}
}

// The restored Copilot login holds the fixture token in exactly the members
// the login store carries, and no token reaches Copilot's environment.
func TestRestoredCopilotLoginHoldsOnlyTheStoreMembers(t *testing.T) {
	directory := testutil.PrivateDir(t)
	env, err := restoredCopilotLogin(directory, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := harness.Managed(harness.NativeCopilot)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(directory, "home", ".copilot", h.SignInFile))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err = json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(config)), slices.Sorted(slices.Values(h.SignInFields))) ||
		!strings.Contains(string(data), copilotFixtureToken) {
		t.Fatalf("the restored login holds %s", data)
	}
	if slices.ContainsFunc(env, func(e string) bool { return strings.Contains(e, copilotFixtureToken) }) {
		t.Fatalf("a token reached Copilot's environment: %v", env)
	}
}

// The fixture answers every account request the gateway serves under a
// gateway-held GitHub token, and treats any other under Copilot's namespaces
// as unmodelled, so the two lists cannot drift apart.
func TestFixtureModelsExactlyTheGatewaysCopilotAccountRequests(t *testing.T) {
	copilot, _ := model.ProviderFor(model.ProviderCopilot)
	f := &fixture{}
	for _, route := range copilot.HeldAccountRoutes {
		w := httptest.NewRecorder()
		if !f.copilotMetadata(w, httptest.NewRequest(route.Method, "https://api.github.com"+route.Path, nil)) ||
			len(f.violations) != 0 {
			t.Fatalf("%s %s is not modelled: %v", route.Method, route.Path, f.violations)
		}
	}
	for _, path := range []string{"/copilot_internal/v2/token", "/copilot/made_up"} {
		f.copilotMetadata(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://api.github.com"+path, nil))
	}
	if len(f.violations) != 2 {
		t.Fatalf("violations = %v, want the two unrecorded requests", f.violations)
	}
}
