package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/endpoints/model"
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
