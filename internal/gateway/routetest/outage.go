package routetest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

// outageMarker in a run's UID makes the ledger of a Tracker fail every read
// and write of that run's accounts, as an unavailable store does.
const outageMarker = "-ledger-outage"

// deletedMarker in a run's UID makes the ledger of a Tracker report that
// run's account as present when it is read, at admission, while it reserves
// from the real, uninitialized account: the account was deleted between the
// two.
const deletedMarker = "-account-deleted"

// budgetUnavailable is the code every route answers a ledger outage with.
const budgetUnavailable = "budget_unavailable"

// errLedgerOutage is the error the ledger of a Tracker returns for an account
// whose run is in an outage.
var errLedgerOutage = errors.New("ledger store unavailable")

var outageTrackers sync.Map // *budget.Tracker -> struct{}

// Tracker is the budget tracker a composition under Check charges: an
// in-memory ledger that fails every read and write of an account whose run's
// UID contains the outage marker, so Check can take any route's ledger down
// for one request (ADR 0082).
func Tracker() *budget.Tracker {
	tracker := budget.NewTrackerWithLedger(outageLedger{Ledger: budget.NewMemoryLedger()})
	outageTrackers.Store(tracker, struct{}{})
	return tracker
}

func canFail(tracker *budget.Tracker) bool {
	_, ok := outageTrackers.Load(tracker)
	return ok
}

type outageLedger struct{ budget.Ledger }

func down(key budget.AccountKey) bool {
	id, _, _ := budget.SplitAccount(string(key))
	return strings.Contains(id, outageMarker)
}

func (l outageLedger) Initialize(ctx context.Context, key budget.AccountKey) error {
	if down(key) {
		return errLedgerOutage
	}
	return l.Ledger.Initialize(ctx, key)
}

func (l outageLedger) Reserve(ctx context.Context, key budget.AccountKey,
	request budget.UsageReservation) (*budget.LedgerReservation, error) {
	if down(key) {
		return nil, errLedgerOutage
	}
	return l.Ledger.Reserve(ctx, key, request)
}

func (l outageLedger) State(ctx context.Context, key budget.AccountKey) (budget.State, error) {
	if down(key) {
		return budget.State{}, errLedgerOutage
	}
	if id, _, _ := budget.SplitAccount(string(key)); strings.Contains(id, deletedMarker) {
		return budget.State{}, nil
	}
	return l.Ledger.State(ctx, key)
}

func (l outageLedger) Seal(ctx context.Context, key budget.AccountKey) (budget.TrustedUsage, error) {
	if down(key) {
		return budget.TrustedUsage{}, errLedgerOutage
	}
	return l.Ledger.Seal(ctx, key)
}

// managedGrant is Grant for a run whose placement issued it a one-unit
// managed allocation of capability, in the account of run id.
func managedGrant(id string, capability api.CapabilityKind) *gateway.ExecutionGrant {
	g := Grant(id, "", "")
	g.Managed = true
	g.Allocations = map[api.CapabilityKind]gateway.Allocation{capability: {
		AccountKey: budget.Account(id, string(capability)), Ceiling: api.EndpointBudget{MaxUnits: 1}}}
	return g
}

// outageRows are the two places a ledger outage reaches a route: the
// handler's charge, for a run with a policy budget, and admission, for a run
// with a managed allocation, whose account is read before the handler runs.
func outageRows(uid string, capability api.CapabilityKind) []struct {
	name  string
	grant *gateway.ExecutionGrant
} {
	return []struct {
		name  string
		grant *gateway.ExecutionGrant
	}{
		{"charge", Grant(uid+outageMarker, "", capability)},
		{"admission", managedGrant(uid+outageMarker+"-managed", capability)},
	}
}

// ledgerOutage serves the route's request at authority with its ledger down,
// once at each place an outage reaches it, and returns what is wrong with
// each answer. Every route must answer 503 budget_unavailable, which clients
// retry, and record the outcome unavailable: an outage is not exhaustion or a
// denial (ADR 0082).
func ledgerOutage(name string, routes gateway.Dispatcher, authority string, served request,
	capability api.CapabilityKind, uid string, events *Recorder,
) []string {
	var problems []string
	for _, row := range outageRows(uid, capability) {
		response := serve(routes, authority, served, row.grant)
		recorded := events.Take()
		label := name + ": ledger outage at " + row.name
		for _, e := range recorded {
			if e.Outcome == audit.Unrecorded {
				problems = append(problems, label+": the handler wrote no record")
			}
		}
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), budgetUnavailable) {
			problems = append(problems, fmt.Sprintf("%s answered %d %q, want 503 %s", label, response.Code,
				strings.TrimSpace(response.Body.String()), budgetUnavailable))
		}
		if !slices.ContainsFunc(recorded, func(e audit.Event) bool {
			return !e.Allowed && e.Outcome == audit.Unavailable && e.Capability == string(capability)
		}) {
			outcomes := make([]string, 0, len(recorded))
			for _, e := range recorded {
				outcomes = append(outcomes, fmt.Sprintf("%s/%s", e.Capability, e.Outcome))
			}
			problems = append(problems, fmt.Sprintf("%s recorded %v, want %s/%s", label, outcomes, capability,
				audit.Unavailable))
		}
	}
	return problems
}

// absentRows are the two places a managed account the ledger confirms is
// absent reaches a route: admission, for an account never initialized or
// deleted before the request, and the handler's charge, for one deleted after
// admission read it.
func absentRows(uid string, capability api.CapabilityKind) []struct {
	name  string
	grant *gateway.ExecutionGrant
} {
	return []struct {
		name  string
		grant *gateway.ExecutionGrant
	}{
		{"admission", managedGrant(uid+"-account-missing", capability)},
		{"charge", managedGrant(uid+deletedMarker, capability)},
	}
}

// accountAbsent serves the route's request for a managed run whose account
// the ledger confirms is absent, and returns what is wrong with each answer.
// Absence is a definite answer, not an outage: every route must refuse the
// request with its own refusal, never 503 budget_unavailable, and record
// refused_budget (ADR 0082).
func accountAbsent(name string, routes gateway.Dispatcher, authority string, served request,
	capability api.CapabilityKind, uid string, events *Recorder,
) []string {
	var problems []string
	for _, row := range absentRows(uid, capability) {
		response := serve(routes, authority, served, row.grant)
		recorded := events.Take()
		label := name + ": managed account absent at " + row.name
		for _, e := range recorded {
			if e.Outcome == audit.Unrecorded {
				problems = append(problems, label+": the handler wrote no record")
			}
		}
		if response.Code == http.StatusServiceUnavailable || strings.Contains(response.Body.String(), budgetUnavailable) {
			problems = append(problems, fmt.Sprintf("%s answered %d %q, want the route's refusal, not 503 %s", label,
				response.Code, strings.TrimSpace(response.Body.String()), budgetUnavailable))
		}
		if !slices.ContainsFunc(recorded, func(e audit.Event) bool {
			return !e.Allowed && e.Outcome == audit.RefusedBudget && e.Capability == string(capability)
		}) {
			outcomes := make([]string, 0, len(recorded))
			for _, e := range recorded {
				outcomes = append(outcomes, fmt.Sprintf("%s/%s", e.Capability, e.Outcome))
			}
			problems = append(problems, fmt.Sprintf("%s recorded %v, want %s/%s", label, outcomes, capability,
				audit.RefusedBudget))
		}
	}
	return problems
}
