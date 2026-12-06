package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
)

type lastEvent struct{ event audit.Event }

func (l *lastEvent) Log(e audit.Event) { l.event = e }

// A failed reservation is answered by its cause, and a stopping gateway
// before any other: another draining call can settle first and exhaust the
// budget before this call's shutdown cancellation reaches the meter
// (86c3b0f7). Only an exhausted budget is exhaustion; a ledger the gateway
// could not reach, or an error it does not recognise, is budget_unavailable
// (ADR 0082).
func TestReservationRefusalFollowsTheCause(t *testing.T) {
	exhausted := &budget.ErrExhausted{UnitsUsed: 1, MaxUnits: 1}
	unavailable := errors.New("ledger store unavailable")
	for _, tc := range []struct {
		name     string
		stopping bool
		protocol providerProtocol
		err      error
		status   int
		code     string
		outcome  audit.Outcome
	}{
		{"stopping, budget exhausted", true, openAIProtocol, exhausted, 503, gatewayStoppingCode, audit.Unavailable},
		{"stopping, budget exhausted, anthropic", true, anthropicProtocol, exhausted, 503, gatewayStoppingMessage,
			audit.Unavailable},
		{"stopping, ledger unavailable", true, openAIProtocol, unavailable, 503, gatewayStoppingCode, audit.Unavailable},
		{"budget exhausted", false, openAIProtocol, exhausted, 429, budgetExhaustedCode, audit.RefusedBudget},
		{"wrapped exhaustion", false, openAIProtocol, fmt.Errorf("reserve: %w", exhausted), 429, budgetExhaustedCode,
			audit.RefusedBudget},
		{"ledger unavailable", false, openAIProtocol, unavailable, 503, "budget_unavailable", audit.Unavailable},
		{"ledger unavailable, anthropic", false, anthropicProtocol, unavailable, 503, "budget_unavailable",
			audit.Unavailable},
		{"account not found", false, openAIProtocol, budget.ErrAccountNotFound, 429, budgetExhaustedCode,
			audit.RefusedBudget},
		{"too many pending calls", false, openAIProtocol, budget.ErrTooManyPending, 429, "too_many_pending_calls",
			audit.RefusedBudget},
		{"cancelled", false, openAIProtocol, context.Canceled, 408, "request_cancelled", audit.Cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drain := NewDrain()
			if tc.stopping {
				if err := drain.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			events := &lastEvent{}
			h := &Handler{Config: HandlerConfig{Drain: drain, AuditLogger: events}, protocol: tc.protocol}
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			// The call's own context is not cancelled: the shutdown has not
			// reached it.
			call := &modelCall{h: h, ctx: t.Context(), r: r}
			w := httptest.NewRecorder()
			h.refuseReservation(w, audit.Event{}, call, tc.err)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || events.event.Outcome != tc.outcome {
				t.Errorf("got %d %s outcome %s, want %d %s outcome %s", w.Code, strings.TrimSpace(w.Body.String()),
					events.event.Outcome, tc.status, tc.code, tc.outcome)
			}
		})
	}
}
