package gateway_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

// A budget error is answered as a refusal only when the budget refused; any
// other error, one the gateway does not recognise included, is an outage
// answered 503 budget_unavailable (ADR 0082). An upstream failure keeps the
// route's answer unless Spend found the budget unavailable.
func TestBudgetAnswersFollowTheClassifiedCause(t *testing.T) {
	const capability = api.CapabilityKubernetesRead
	exhausted := &budget.ErrExhausted{UnitsUsed: 1, MaxUnits: 1}
	refused := gateway.Refusal{Status: http.StatusTooManyRequests, Message: "exhausted"}
	failed := gateway.Refusal{Status: http.StatusBadGateway, Message: "upstream request failed"}
	unavailable := gateway.BudgetUnavailable(capability)
	if unavailable.Status != http.StatusServiceUnavailable || unavailable.Code != "budget_unavailable" ||
		unavailable.Outcome != audit.Unavailable {
		t.Fatalf("BudgetUnavailable = %+v", unavailable)
	}
	withOutcome := func(r gateway.Refusal, o audit.Outcome) gateway.Refusal { r.Outcome = o; return r }
	for _, tc := range []struct {
		name             string
		err              error
		budget, upstream gateway.Refusal
	}{
		{"exhausted", exhausted, withOutcome(refused, audit.RefusedBudget), withOutcome(failed, audit.UpstreamFailed)},
		{"exhausted, classified", gateway.ClassifyBudget(exhausted), withOutcome(refused, audit.RefusedBudget),
			withOutcome(failed, audit.RefusedBudget)},
		{"wrapped exhaustion", fmt.Errorf("reserve: %w", exhausted), withOutcome(refused, audit.RefusedBudget),
			withOutcome(failed, audit.UpstreamFailed)},
		{"monetary cap without pricing", budget.ErrNoMonetaryPricing, withOutcome(refused, audit.RefusedBudget),
			withOutcome(failed, audit.UpstreamFailed)},
		{"ledger unavailable", errLedgerUnavailable, unavailable, withOutcome(failed, audit.UpstreamFailed)},
		{"ledger unavailable, classified", gateway.ClassifyBudget(errLedgerUnavailable), unavailable, unavailable},
		{"account not found", budget.ErrAccountNotFound, withOutcome(refused, audit.RefusedBudget),
			withOutcome(failed, audit.UpstreamFailed)},
		{"account not found, classified", gateway.ClassifyBudget(fmt.Errorf("reserve: %w", budget.ErrAccountNotFound)),
			withOutcome(refused, audit.RefusedBudget), withOutcome(failed, audit.RefusedBudget)},
		{"unrecognised", errors.New("anything"), unavailable, withOutcome(failed, audit.UpstreamFailed)},
	} {
		if got := gateway.BudgetRefusal(capability, tc.err, refused); got != tc.budget {
			t.Errorf("%s: BudgetRefusal = %+v, want %+v", tc.name, got, tc.budget)
		}
		if got := gateway.UpstreamRefusal(capability, tc.err, failed); got != tc.upstream {
			t.Errorf("%s: UpstreamRefusal = %+v, want %+v", tc.name, got, tc.upstream)
		}
	}
	if got := gateway.ClassifyBudget(gateway.ClassifyBudget(exhausted)); !errors.Is(got, gateway.ErrRefusedBudget) ||
		errors.Is(got, gateway.ErrBudgetUnavailable) || got.Error() != exhausted.Error() {
		t.Errorf("ClassifyBudget changed a classified error: %v", got)
	}
}

// A refusal made inside a protocol library replaces the library's reply;
// one made after the reply began, or without ServeRefusable, does not.
func TestServeRefusableReplacesTheProtocolReply(t *testing.T) {
	refusal := gateway.BudgetUnavailable(api.CapabilityKind("mcp.docs"))
	for _, tc := range []struct {
		name          string
		refuseFirst   bool
		status        int
		body, refused string
	}{
		{"refused before the reply", true, http.StatusServiceUnavailable,
			"budget_unavailable: budget accounting for mcp.docs is unavailable; retry later\n", "true"},
		{"refused after the reply began", false, http.StatusOK, `{"jsonrpc":"2.0"}`, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := ""
			w := httptest.NewRecorder()
			gateway.ServeRefusable(w, httptest.NewRequest(http.MethodPost, "/", nil),
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.refuseFirst {
						refused = fmt.Sprint(gateway.RefuseReply(r.Context(), refusal))
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Cache-Control", "no-cache")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0"}`))
					if !tc.refuseFirst {
						refused = fmt.Sprint(gateway.RefuseReply(r.Context(), refusal))
					}
				}))
			if w.Code != tc.status || w.Body.String() != tc.body || refused != tc.refused {
				t.Errorf("got %d %q refused=%s, want %d %q refused=%s", w.Code, w.Body, refused, tc.status, tc.body, tc.refused)
			}
			if tc.refuseFirst && (w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("Cache-Control") != "") {
				t.Errorf("refusal headers %v", w.Header())
			}
		})
	}
	if gateway.RefuseReply(context.Background(), refusal) {
		t.Error("RefuseReply accepted a request that ServeRefusable does not serve")
	}
}

// Spend tells a budget that refused the request from one that could not be
// read, and keeps the budget's own text for the handlers that reply with it.
func TestSpendClassifiesBudgetErrorsAndKeepsTheirText(t *testing.T) {
	ctx := context.Background()
	exhausted := budget.NewTracker().Meter("exhausted-account", api.EndpointBudget{MaxUnits: 1})
	if err := exhausted.SpendRequest(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		meter *budget.Meter
		want  error
		text  string
	}{
		{"no budget", nil, nil, ""},
		{"budget exhausted", exhausted, gateway.ErrRefusedBudget, "budget exhausted: 1 units used, limit 1"},
		{"monetary cap without pricing", budget.NewTracker().Meter("cost", api.EndpointBudget{MaxUnits: 5, MaxCostMicros: 1}),
			gateway.ErrRefusedBudget, "budget: endpoint has no trusted monetary pricing"},
		{"ledger unavailable", budget.NewTrackerWithLedger(failingLedger{}).Meter("failing", api.EndpointBudget{MaxUnits: 5}),
			gateway.ErrBudgetUnavailable, errLedgerUnavailable.Error()},
	} {
		err := gateway.Spend(budget.WithMeter(ctx, tc.meter))
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, tc.want) || err.Error() != tc.text {
			t.Errorf("%s: Spend() = %v, want %v with text %q", tc.name, err, tc.want, tc.text)
		}
	}
}
