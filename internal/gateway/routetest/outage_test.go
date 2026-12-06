package routetest

import (
	"net/http"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

// selectedRoute is a route that selects mcpCapability and charges it as the
// named MCP handler does, answering a budget error with answer.
func selectedRoute(tracker *budget.Tracker, events *Recorder,
	answer func(error) gateway.Refusal) gateway.Dispatcher {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, _ := gateway.IdentityFromContext(r.Context())
		event := gateway.AuditEvent(r.Context(), "fixture")
		event.Capability = string(mcpCapability)
		meter, err := identity.Meter(r.Context(), tracker, mcpCapability)
		if err == nil {
			err = gateway.Spend(budget.WithMeter(r.Context(), meter))
		}
		if err != nil {
			gateway.RefuseText(r.Context(), w, events, event, answer(err))
			return
		}
		event.Allowed, event.Outcome = true, audit.Served
		gateway.Record(r.Context(), events, event)
	})
	return gateway.Dispatcher{"fixture.route:443": {Admission: gateway.AdmitSelected, Handler: handler,
		Budgets: tracker, AuditLogger: events}}
}

// The ledger outage row names the route and the place the outage reached
// when a route answers it as exhaustion, and passes a route that answers
// with gateway.BudgetRefusal.
func TestLedgerOutageNamesARouteThatAnswersAnOutageAsExhaustion(t *testing.T) {
	served, _ := servedRequest("fixture.route:443", gateway.Route{Admission: gateway.AdmitSelected, Handler: http.NotFoundHandler()})
	for _, tc := range []struct {
		name   string
		answer func(error) gateway.Refusal
		want   []string
	}{
		{"as exhaustion", func(err error) gateway.Refusal {
			return gateway.Refusal{Outcome: gateway.SpendOutcome(err), Status: http.StatusTooManyRequests, Message: err.Error()}
		}, []string{
			`fixture.route:443: ledger outage at charge answered 429 "ledger store unavailable", want 503 budget_unavailable`,
			`fixture.route:443: ledger outage at admission answered 429 "ledger store unavailable", want 503 budget_unavailable`,
		}},
		{"by its cause", func(err error) gateway.Refusal {
			return gateway.BudgetRefusal(mcpCapability, err, gateway.Refusal{Status: http.StatusTooManyRequests, Message: err.Error()})
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := &Recorder{}
			routes := selectedRoute(Tracker(), events, tc.answer)
			problems := ledgerOutage("fixture.route:443", routes, "fixture.route:443", served, mcpCapability, "fixture", events)
			if strings.Join(problems, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(problems, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// Tracker fails only the accounts of a run with the outage marker, and
// canFail tells its trackers from any other, which Check refuses.
func TestTrackerTakesDownOnlyMarkedRuns(t *testing.T) {
	tracker := Tracker()
	if !canFail(tracker) || canFail(budget.NewTracker()) {
		t.Fatal("canFail does not tell a routetest tracker from another")
	}
	ctx := t.Context()
	limits := api.EndpointBudget{MaxUnits: 1}
	if err := tracker.Meter(budget.Account("run", "x"), limits).SpendRequest(ctx); err != nil {
		t.Fatalf("an unmarked run's ledger failed: %v", err)
	}
	if err := tracker.Meter(budget.Account("run"+outageMarker, "x"), limits).SpendRequest(ctx); err == nil ||
		budget.IsExhausted(err) {
		t.Fatalf("a marked run's ledger did not fail as unavailable: %v", err)
	}
}
