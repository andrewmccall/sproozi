# Capabilities and gateways

A run requests [capabilities](../../GLOSSARY.md#capability). Policy decides
which requests are allowed and sets their limits. The
[gateway](../../GLOSSARY.md#gateway) checks each service operation against the
run and current policy. Service credentials stay in the gateway. A model
provider credential is either held by the gateway or the harness's own
sign-in, which the gateway forwards only to that provider while still checking
and counting each call ([ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md)).

Read [core concepts](core-concepts.md) for an introduction to runs, templates,
runtimes and policies. This page explains how their permission checks combine.

```mermaid
flowchart LR
    Run[AgentRun requested capabilities]
    Policy[AgentPolicy allowed capabilities and bounds]
    Template[AgentTemplate selected egress profiles ]
    Runtime[AgentRuntime shared gateway endpoint and Pod template]
    Gateways[Shared gateway with Semantic, Protocol and Destination handlers]

    Run --> Gateways
    Policy --> Gateways
    Template --> Gateways
    Runtime --> Gateways
```

## Mental model

The gateway checks different information for different types of request. The
implementation calls these enforcement tiers:

| Tier | What the gateway checks | Example |
| --- | --- | --- |
| Semantic | Service resources and actions. | Read Pods in one namespace or create a PR from a run-owned branch. |
| Protocol | Allowed operations and request arguments. | Call selected MCP tools with restricted arguments. |
| Destination | Exact network host, port and protocol. | Send HTTPS requests to one approved host. |

These tiers describe what the gateway understands. They are not increasing
permission levels. Destination access cannot restrict service actions as
precisely as a handler that understands those actions.

CLI, HTTP proxy and MCP are ways to send requests. They do not determine the
enforcement tier. For example, the demo's `kubectl`, `git` and `gh` calls use
Semantic checks because the gateway checks their resources and actions.
Installing a tool does not grant service access.

The resources have separate responsibilities:

- `AgentRun` requests an explicit capability subset.
- `AgentPolicy` allows or denies that subset and sets limits.
- `AgentTemplate` supplies trusted instructions and selects egress profiles.
- `AgentRuntime` selects the gateway endpoint and Pod configuration.
- The gateway authenticates the run and checks the requested operation.

## How capability grants become usable

### `model.inference`

The run must request `model.inference`, and current policy must allow it. An
optional `AgentPolicy.spec.budgets[model.inference]` entry limits tokens and
cost. These limits are not hard spending ceilings; see
[security hardening](../reference/security-hardening.md#model-budgets-are-not-hard-spending-ceilings).

### `network.egress`

All of these conditions must hold:

1. The run requests `network.egress`.
2. The policy permits the named egress profile.
3. The template selects the same profile.
4. The gateway approves the exact destination host, port and protocol.

A run that requests it from a template with no profile fails at admission.

### `github.pull_request`

The run requests `github.pull_request`, and the policy must name at least one
repository, or the run fails at admission. The gateway checks the run, approved
repository scope and revision contract before publishing a PR. The sandbox
receives no GitHub provider credentials.

### `mcp.<server>`

A remote MCP server must have an approved HTTPS endpoint in the gateway
registry. The run must request its named capability, and current policy must
explicitly allow its tools. The gateway checks arguments against the discovered
input schema and any additional policy restrictions.

Each incoming request uses a private upstream session. Attempted tool calls
count against the Run UID and named capability budget. MCP provider credentials
stay in the gateway. Native Kubernetes MCP instead uses `kubernetes.read` and the
same Semantic handler as Kubernetes REST reads.

See [configured MCP](../reference/configured-mcp.md), [native Kubernetes
MCP](../reference/kubernetes-mcp.md) and [ADR
0001](../adr/0001-mcp-capabilities-through-shared-gateway.md). For the full
capability list, including package downloads, see [permissions and
capabilities](../reference/permissions-and-capabilities.md).

## Why this matters

Prompts can't grant permissions. Every request must get past the network
boundary, the run identity, the requested capabilities, current policy and the
upstream service's own restrictions. These checks must hold even if the task
text is hostile or the sandbox is compromised.

Deployment still requires enforced network isolation, inspected TLS, namespace
separation, GitHub protections and durable gateway state. See [security
hardening](../reference/security-hardening.md) for the controls and known
limits.

## Implementation map

Each service handler implements `http.Handler` beneath `internal/endpoints`. The
shared gateway routes requests to these handlers.

| Tier | Module | Supported behaviour |
| --- | --- | --- |
| Semantic | `internal/endpoints/kubernetes`, `internal/endpoints/github`, `internal/endpoints/model`, `internal/endpoints/packages` | Service-specific action checks. |
| Protocol | `internal/endpoints/mcp` | Registered remote tools, discovered input schemas and additional policy argument restrictions. |
| Destination | `internal/endpoints/destination` | Inspected HTTPS to exact profile hosts and ports. |

`internal/proxytransport` handles authentication, TLS inspection, session
revocation and removal of workload credential headers. It validates each
execution grant once, at that boundary. `Dispatcher` in
`internal/gateway/dispatch.go` selects the `Route` for an exact authority. The
route is the single source of the capability and enforcement tier. Before any
handler runs, the dispatcher denies and audits a request whose run or current
policy does not grant the route's capability. Dispatcher denials use one JSON
error body that Anthropic and OpenAI clients parse. Handlers start audit
events with `gateway.AuditEvent`, which copies the route's capability and tier, and then
check the operation itself. The MCP route has no fixed capability. Its handler
selects the named capability from the validated gateway path and checks it with
the same `ExecutionGrant.Permits`.

`internal/endpoints/authorities.go` lists the semantic service authorities.
Each endpoint package owns its own authority constant, and both the shared and
Docker gateways reserve every listed authority.

Destination routes come from configured egress profiles. The inspection
certificate must cover every workload destination host. Registered MCP provider
addresses are reserved against destination routing; the gateway validates their
upstream TLS separately. Semantic service addresses stay reserved even if their
handler is disabled. Generic egress cannot bypass a disabled service handler.

Raw CONNECT tunnels, plaintext HTTP, protocol upgrades and request trailers are
unsupported; a chunked request body is accepted. One upgrade is served: the
WebSocket of Codex's remote control, while a person has it on for the session
([ADR 0098](../adr/0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)). The
shared dispatcher preserves streaming responses. Model handlers stream
responses too, reading usage from the stream as it passes.

## Endpoint interface and spending

The dispatcher supplies the authenticated run and its route in request context.
For fixed native capabilities it checks the capability grant with
`gateway.Admit` and supplies an optional `budget.Meter`. The MCP handler
resolves its named capability and meter from the path and current policy.

Every route that has a handler declares how a request is admitted
([ADR 0070](../adr/0070-gateway-routes-declare-admission-and-requests-record-one-decision.md)):

| `Route.Admission` | Who admits | Declare |
| --- | --- | --- |
| `AdmitCapability` (zero value) | The dispatcher checks and meters `Capability`. | `Capability` |
| `AdmitSelected` | The handler selects a capability from the request and checks it itself, as named MCP does. | No `Capability` |

`Dispatcher.Validate` refuses any other combination, and both compositions
call it before serving, so the gateway does not start with an undeclared
route. The dispatcher also refuses, and records, a request to an undeclared
route, so a composition that skipped `Validate` cannot serve one unchecked. A
route without a handler is a reserved, closed authority.

Each dispatched request records one decision. A handler builds its event with
`gateway.AuditEvent`, sets `outcome` (see
[audit records](../reference/gateway-certificates.md#audit-records)) and writes
it with `gateway.Record`. A request that is unrecorded by design calls
`gateway.Unrecorded` with one of its three listed reasons. If a handler
returns having done neither, the dispatcher writes an `unrecorded` event for
the route, so a handler built without an audit writer is visible rather than
silent. A sandbox cannot cause an `unrecorded` record: one means a handler
omitted a record. Per-request handlers charge with `gateway.Spend`, whose error says
whether the budget refused the request (`gateway.ErrRefusedBudget`) or could
not be read (`gateway.ErrBudgetUnavailable`). Only a definite answer from the
budget is a refusal: an exhausted allowance, a monetary cap without pricing,
or a managed account the ledger confirms is absent. Any other budget error,
one the gateway does not recognise included, is an outage, and every route
answers it 503 `budget_unavailable`
([ADR 0082](../adr/0082-a-budget-the-gateway-cannot-account-is-answered-503-on-every-route.md)).
A handler answers a budget error with `gateway.BudgetRefusal`, or an error
that may come from `Spend` or its upstream call with
`gateway.UpstreamRefusal`, passing its own answer for a refusal; both give
the outage answer for anything else.

To add a route:

1. Give it a capability, or declare `AdmitSelected` if its handler selects
   and checks its own.
2. Charge each authorized upstream request with `gateway.Spend` before
   sending it, and answer its error with `gateway.BudgetRefusal` or
   `gateway.UpstreamRefusal`; or list the handler in `routetest.Free` with
   the record that decided it is free.
3. Record every reply with `gateway.Record` and the outcome of its cause, or
   mark a deliberate omission with `gateway.Unrecorded`.
4. Serve a `model.inference` authority only from the provider table
   (`internal/endpoints/model/providers.go`): both compositions take their
   model routes from `Provider.Routes`, and a model authority the table does
   not name stays reserved and closed.
5. Add the handler's served request to `internal/gateway/routetest/routetest.go`,
   which both enumeration tests use; a handler it does not know fails them.
   The contract proves one served request spends, and that the route answers
   503 `budget_unavailable` and records `unavailable` when its ledger is
   down, at its charge and at a managed allocation's admission; compose the
   budgets with `routetest.Tracker`, or the route fails. Add outcome record rows for
   each operation that charges differently, then rerun the records with
   `-update-records` and review the rows that change.

`internal/budget` defines shared accounting rules and memory and Kubernetes
storage adapters. `Meter.Spend` charges known usage before forwarding.
`Meter.Reserve` holds capacity for variable usage. The handler then settles
actual usage or releases the reservation.

Model handlers settle provider-reported usage at administrator prices, and
charge an interrupted call an estimate capped at its reservation
([ADR 0028](../adr/0028-streamed-model-responses-and-estimated-interrupts.md)).
[Security hardening](../reference/security-hardening.md#model-budgets-are-not-hard-spending-ceilings)
explains why that is not a hard ceiling. Other native handlers charge one unit
per authorized upstream request. GitHub charges one unit per workload request,
before its first upstream request; the repository resolve and read-back it makes
for its own checks are not charged
([ADR 0088](../adr/0088-a-github-unit-is-one-workload-request.md)).
Configured MCP charges one unit before each tool call, including calls that
fail. Its initialization and discovery have separate limits and cost no units.

## Future extensions

The [managed-server proposal](future-architecture/managed-mcp-servers.md) describes
server lifecycle support and stronger service-specific checks. CLI and HTTP
delivery remain available alongside MCP.
