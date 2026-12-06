# 0082: A budget the gateway cannot account is answered 503 budget_unavailable on every route

Status: accepted
Date: 2026-12-05

Replaces part of
[ADR 0070](0070-gateway-routes-declare-admission-and-requests-record-one-decision.md):
its rule that handlers keep their budget statuses and messages until each is
changed deliberately, for the case where the gateway could not account. It
also extends ADR 0070's enumeration test with a ledger outage on every route.
The rest of ADR 0070 is unchanged.

## Problem and constraints

[ADR 0070](0070-gateway-routes-declare-admission-and-requests-record-one-decision.md)
made every request record one outcome, and `gateway.Spend` tells a budget
that refused a request (`ErrRefusedBudget`) from one the gateway could not
read (`ErrBudgetUnavailable`). It left each handler's status as it was. On
main at a0ce1e7c a [budget ledger](../../GLOSSARY.md#budget-ledger) that
could not be read or written was recorded as `unavailable` on every route, but
answered as something else:

| Route | Where the outage was found | Answer |
| --- | --- | --- |
| Any route the dispatcher admits | A managed allocation's account read at admission | 403 `allocation_denied`, type `permission_error` |
| Model inference (OpenAI, Anthropic, Copilot, ChatGPT) | Reserving the call | 429 `budget_exhausted`, type `budget_error` |
| Package installs, egress destinations | Charging the request | 429 with the ledger's error text |
| GitHub | Charging any upstream request | 502 `upstream request failed`, or 403 `repository not permitted by policy` while resolving a GraphQL repository ID |
| Kubernetes REST | Charging the request | 403 `kubernetes request denied` |
| Kubernetes `/mcp`, named MCP | Charging a tool call | The protocol's tool error, HTTP 200 |
| Named MCP | A managed account read before the call | 503 `MCP budget accounting unavailable`, without a code |

A 403 `permission_error` tells model SDKs not to retry, and a 429
`budget_exhausted` tells the agent and its user that the budget is spent and
should be raised. Neither is true: nothing refused the request, and the
same request may succeed once the ledger is back.

This is one instance of a mistake class: a result the gateway could not
observe was collapsed into a definite answer. The model handler had the same
mistake before 86c3b0f7, where every reservation error that was not a
cancellation or too many pending calls fell through to 429
`budget_exhausted`, including one met while the gateway was stopping; that
fix checked `Drain.Stopping()` first and answers 503.

Constraints:

- Real refusals keep their answers. An exhausted budget, a missing or
  exhausted managed allocation, a monetary cap on an endpoint without
  pricing and too many pending model calls answer as before.
- A definite answer is not an outage. A managed account the ledger confirms
  is absent, for example because its BudgetLedger was deleted, does not come
  back when the request is retried, so it is refused like a denied
  allocation; answering it 503 would make agents retry it until the run ends.
- A stopping gateway still answers model calls 503 `gateway_stopping`, before
  any budget cause.
- Each protocol keeps its body format: model clients parse the OpenAI or
  Anthropic JSON error shape; git, pip and kubectl print a text body; MCP
  clients read the HTTP reply before the JSON-RPC one.
- Every request still records exactly one outcome, and nothing is charged for
  a request the gateway could not account.

## Decision

1. **The cause decides the answer, in one place.** `internal/gateway/spend.go`
   holds the rule:
   - `ClassifyBudget(err)` classifies an error from the budget. Only a
     definite answer matches `ErrRefusedBudget`: an exhausted allowance, a
     monetary cap without pricing, or `budget.ErrAccountNotFound`, a managed
     account the ledger confirms is absent. Every other error, including one
     the gateway does not recognise, matches `ErrBudgetUnavailable`. `Spend`
     uses it, and `ExecutionGrant.Meter` classifies its own errors: a denied
     managed allocation, or a managed account the ledger confirms is absent,
     is refused, and a missing tracker or a managed account it cannot read
     is unavailable.
   - `BudgetUnavailable(capability)` is the one outage answer: 503, type
     `api_error`, code `budget_unavailable`, message `budget accounting for
     <capability> is unavailable; retry later`, outcome `unavailable`.
   - `BudgetRefusal(capability, err, refused)` answers an error from the
     budget: `refused`, the route's own answer, only when `ClassifyBudget`
     finds that the budget refused, and `BudgetUnavailable` otherwise.
   - `UpstreamRefusal(capability, err, failed)` answers an error that may
     come from `Spend` or from the upstream call: `BudgetUnavailable` when
     `err` matches `ErrBudgetUnavailable`, and `failed`, the route's own
     answer, otherwise.

   A handler passes its existing literal as `refused` or `failed`, so a real
   refusal keeps its answer and an outage can never be given it.

   Absence is a definite answer because every read that reports it is
   authoritative. The gateway's Kubernetes ledger reads BudgetLedgers with
   an uncached client (`client.New` without a cache; only the authority
   reads use the watch cache) and reports `ErrAccountNotFound` only for a
   `NotFound` from the API server; the local service's file ledger reads the
   file; the in-memory ledger reads its map. Every other read error is
   returned as it is, and is unavailable. A managed account cannot be absent
   because it is not created yet: the Kubernetes placement initializes every
   account before it records the session prepared, and the Docker gateway
   before it activates the grant, so no request authenticates first. A
   managed reservation that finds the account absent, because it was
   deleted after admission read it, returns an error wrapping
   `ErrAccountNotFound` too, so the handler's charge refuses it the same
   way.

2. **Every route uses them.**

   | Route | Function | Outage answer, body |
   | --- | --- | --- |
   | Dispatcher (`gateway.Admit`) | `BudgetRefusal` | The dispatcher's JSON body |
   | Model (`refuseReservation`, after the stopping check) | `BudgetRefusal` | The dispatcher's JSON body |
   | Package installs, egress destinations | `BudgetRefusal` | Text |
   | GitHub, every upstream request | `UpstreamRefusal` | Text |

   Superseded in part 2026-12-05 by
   [ADR 0088](0088-a-github-unit-is-one-workload-request.md): GitHub charges
   once per workload request, before its first upstream request, and answers
   that charge with `BudgetRefusal`.
   | Kubernetes REST and `/mcp` tool calls | `UpstreamRefusal` | Text |
   | Named MCP, admission and tool calls | `BudgetRefusal` | Text |

   The JSON body is ADR 0016's, which both SDK families parse; on a model
   route it is a superset of the OpenAI and Anthropic shapes and carries the
   code on Anthropic too, whose own error shape has none. A text body is
   `budget_unavailable: ` followed by the message (`Refusal.Text`). Package
   installs, egress, GitHub and named MCP admission write it with the record
   through `gateway.RefuseText`, whose record keeps the message alone as its
   reason. Kubernetes and MCP tool calls record the request where they
   charge, as before, and the text is written where the route replies.

3. **An MCP tool call's outage replaces the protocol reply.** The MCP library
   writes the reply after the tool returns. `gateway.ServeRefusable` serves
   the named MCP handler and the Kubernetes `/mcp` library; a tool that meets
   an outage calls `gateway.RefuseReply`, and the 503 text is written in
   place of the library's first status, body or flush. A reply that has
   already begun stands, and still carries `budget_unavailable` in the tool
   error's text.

4. **One test takes every route's ledger down.** `routetest.Check`, which
   both compositions run over every composed route, now serves each route's
   request twice with its ledger down: once for a run with a policy budget,
   where the handler's charge meets the outage, and once for a run with a
   managed allocation, where admission reads the account. Each must answer
   503 with `budget_unavailable` and record `unavailable` for the route's
   capability. It also serves each route's request twice for a managed run
   whose account the ledger confirms is absent: once never initialized, found
   at admission, and once deleted after admission read it, found by the
   handler's charge. Each must answer the route's refusal, not 503
   `budget_unavailable`, and record `refused_budget`. Compositions build their budgets with `routetest.Tracker`,
   whose ledger fails every account of a run with a marker in its UID; a
   route whose tracker cannot be taken down fails, naming the route. A new
   route gets the rows with its served request; only a route listed as free
   (ADR 0047, ADR 0025) has none, because it charges nothing.

## Alternatives

- **Change each handler's status literal to 503.** It fixes today's routes,
  but the rule would live in eight places again, and the next handler that
  answers an error it does not recognise would repeat the mistake. Rejected
  for one classification with outage as its default.
- **Default an unrecognised error to the route's refusal.** That is the
  mistake class itself: the gateway would answer something it did not
  observe. Rejected; an unrecognised budget error is unavailable.
- **One body on every route.** git, pip and kubectl would print JSON. Rejected
  as ADR 0070 rejected it.
- **The model handler's own error shapes for the outage.** It keeps the model
  routes' bodies uniform, but the Anthropic shape has no code, so an agent
  could not tell `budget_unavailable` from another 503 without parsing the
  message. Rejected for the dispatcher's body, which the same request gets
  when admission finds the outage.
- **Answer 429 with `Retry-After`.** 429 says the client sent too much; an
  outage is the gateway's failure, a 5xx. Rejected.
- **Leave MCP tool calls answering in protocol, HTTP 200.** MCP clients do not
  retry a tool error either way, but the route would answer an outage
  differently from every other route and the guard would need an exception.
  Rejected for replacing the reply while nothing has been written.
- **Answer a managed account the ledger does not hold 503, as an outage.**
  The placement initialized it before the execution started, so its absence
  means the ledger lost it. But the read that reports it is authoritative,
  and nothing brings the account back: the run would be answered 503 on
  every request until it ends, and agents would retry it indefinitely, which
  is the mistake class in reverse. Rejected; it is refused as a denied
  allocation is, with outcome `refused_budget`.
- **Confirm an absence with a second, live read before refusing.** Needed
  only for a read that can lag. Every ledger read that reports absence is
  already live, so a second read adds a round trip and proves nothing.
  Rejected while that holds; see the revisit conditions.

## Tradeoffs and consequences

- Model clients retry a 503 as they retry any server error, so an agent
  rides out a short ledger outage instead of stopping with "budget
  exhausted"; a long outage costs their retries and then fails with
  `budget accounting ... is unavailable; retry later`. pip retries a 503;
  git and kubectl report it.
- A managed run whose BudgetLedger was deleted is refused: 403
  `allocation_denied` at admission, as before, or the route's own refusal
  for a request admitted before the deletion. Its audit records say
  `refused_budget`, where admission recorded `unavailable` before.
- On GitHub, an outage met after a pull request was created, while reading it
  back, is now 503, where it was 502; a client that retries the create meets
  GitHub's refusal of a second pull request for the same branch.
  Superseded in part 2026-12-05 by
  [ADR 0088](0088-a-github-unit-is-one-workload-request.md): the read-back is
  no longer charged, so it can no longer meet the ledger.
- Exhaustion answers still differ by route (403, 429, 502, text or JSON), as
  ADR 0070 recorded, and are not changed here. A monetary cap on a named MCP
  server, which no MCP server can price, is a budget refusal: the handler
  refuses it before connecting upstream with `BudgetRefusal`, 403 and the
  budget's message, where it answered 503 `MCP budget accounting
  unavailable`.
- The recorded outcomes of each handler (`testdata/outcomes.txt`) change only
  in the rows that meet an outage, in their status and body (every such row
  was already `unavailable`), and in the dispatcher's managed account
  missing row, which keeps its 403 and now records `refused_budget`.

## Revisit conditions

- A client that must not retry, or needs `Retry-After`, uses a route.
- The exhaustion answers are made uniform.
- The MCP library starts writing a tool call's reply before the tool returns;
  the ledger outage rows then fail on the MCP routes.
- A budget error appears that is neither a refusal nor an outage.
- A ledger read that can report absence goes through a cache or informer, or
  accounts start being created after their grant authenticates. An absence
  must then be confirmed with a live read before it is refused, and answered
  503 otherwise.

## Links

- Implementation: `internal/gateway/spend.go`, `internal/gateway/refusal.go`,
  `internal/gateway/admit.go`, `internal/gateway/grant.go`,
  `internal/endpoints/model/handler.go`, `internal/endpoints/packages/handler.go`,
  `internal/endpoints/destination/handler.go`,
  `internal/endpoints/github/handler.go`, `internal/endpoints/github/graphql.go`,
  `internal/endpoints/kubernetes/handler.go`,
  `internal/endpoints/kubernetes/mcp.go`, `internal/endpoints/mcp/handler.go`,
  `internal/budget/ledger.go` (a managed reservation's absent account)
- Tests: `internal/gateway/routetest/outage.go` run by both
  `routes_contract_test.go`, `internal/gateway/routetest/outage_test.go`,
  `internal/gateway/spend_test.go`,
  `internal/endpoints/model/reservation_refusal_test.go`, and the
  `outcome_record_test.go` rows named `ledger unavailable`
- Reference: [endpoint budgets](../reference/agentpolicy.md#budget-answers),
  [audit records](../reference/gateway-certificates.md#audit-records),
  [model calls that aren't charged](../guides/model-provider-auth.md#calls-that-arent-charged)
- Related: [ADR 0016](0016-dispatcher-capability-enforcement-and-fresh-revalidation.md)
  (the dispatcher's JSON body),
  [ADR 0045](0045-budget-ledgers-are-a-custom-resource.md),
  [ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md)
