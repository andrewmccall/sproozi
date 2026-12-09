package gateway

import (
	"context"
	"errors"
	"net/http"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
)

// ErrRefusedBudget: the budget refused the request, because it is exhausted,
// because it has a monetary cap on an endpoint without pricing, or because the
// ledger confirms the run's managed account does not exist.
var ErrRefusedBudget = errors.New("gateway: budget refused the request")

// Spend charges one upstream request to the meter in ctx; a request without a
// meter has no configured budget and is not charged. The error matches
// ErrRefusedBudget or ErrBudgetUnavailable and keeps the budget's own text.
func Spend(ctx context.Context) error {
	return ClassifyBudget(budget.FromContext(ctx).SpendRequest(ctx))
}

// ClassifyBudget classifies an error the budget returned, keeping its text.
// Only a definite answer from the budget matches ErrRefusedBudget: an
// exhausted allowance, a monetary cap on an endpoint without pricing, or an
// account the ledger confirms is absent, which a live read reports and which
// no retry brings back. Every other error, including one the gateway does not
// recognise, matches ErrBudgetUnavailable: an error that does not say the
// budget refused says only that the gateway could not account. An error
// already classified is returned unchanged.
func ClassifyBudget(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrRefusedBudget) || errors.Is(err, ErrBudgetUnavailable):
		return err
	case budget.IsExhausted(err) || errors.Is(err, budget.ErrNoMonetaryPricing) ||
		errors.Is(err, budget.ErrAccountNotFound):
		return spendError{kind: ErrRefusedBudget, err: err}
	default:
		return spendError{kind: ErrBudgetUnavailable, err: err}
	}
}

// spendError classifies a budget error without changing its text.
type spendError struct{ kind, err error }

func (e spendError) Error() string   { return e.err.Error() }
func (e spendError) Unwrap() []error { return []error{e.kind, e.err} }

// BudgetUnavailableCode is the error code of every route's answer to a
// budget it could not account, ADR 0082.
const BudgetUnavailableCode = "budget_unavailable"

// BudgetUnavailable is every route's answer to a request whose budget the
// gateway could not account: 503 budget_unavailable, which clients retry.
func BudgetUnavailable(capability api.CapabilityKind) Refusal {
	return Refusal{Outcome: audit.Unavailable, Status: http.StatusServiceUnavailable, Type: "api_error",
		Code: BudgetUnavailableCode, Message: "budget accounting for " + string(capability) + " is unavailable; retry later"}
}

// BudgetRefusal is the answer to a request the budget did not admit with
// err, an error from the budget. refused is the route's own answer to a
// refused budget, and is given only when ClassifyBudget finds that the budget
// refused; any other error is answered BudgetUnavailable. Its Outcome is
// set to refused_budget when empty.
func BudgetRefusal(capability api.CapabilityKind, err error, refused Refusal) Refusal {
	if !errors.Is(ClassifyBudget(err), ErrRefusedBudget) {
		return BudgetUnavailable(capability)
	}
	if refused.Outcome == "" {
		refused.Outcome = audit.RefusedBudget
	}
	return refused
}

// UpstreamRefusal is the answer to a request whose upstream call failed with
// err, which may be Spend's error before the request was sent. A budget the
// gateway could not account is answered BudgetUnavailable; any other error,
// a refused budget included, gets failed, the route's own answer, with its
// Outcome set by FailureOutcome when empty.
func UpstreamRefusal(capability api.CapabilityKind, err error, failed Refusal) Refusal {
	if errors.Is(err, ErrBudgetUnavailable) {
		return BudgetUnavailable(capability)
	}
	if failed.Outcome == "" {
		failed.Outcome = FailureOutcome(err)
	}
	return failed
}
