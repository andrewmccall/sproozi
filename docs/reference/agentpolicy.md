# AgentPolicy

`AgentPolicy` sets the permissions and limits for an `AgentRun`. It defines
allowed capabilities, resources, usage and execution duration. The gateway
checks current policy on service requests, so policy changes can affect active
runs.

## What it defines

- allowed capability kinds
- Kubernetes namespace and resource scope
- GitHub repository scope
- named MCP server tools and additional argument restrictions
- named egress profiles
- optional per-capability consumption budgets
- package ecosystem, artifact digest and dependency scope
- maximum runtime-selected resources
- maximum execution duration
- terminal retention TTL
- optional cap on concurrent active runs
- optional lower deadline for each model call

## Key fields

```yaml
spec:
  allowedCapabilities:
    - kubernetes.read
    - github.pull_request
    - model.inference
    - network.egress
  kubernetesRead:
    namespaces:
      - sproozi-demo
    resources:
      - pods
      - pods/log
      - events
      - services
      - deployments
      - replicasets
      - statefulsets
  githubPullRequest:
    repositories:
      - andrewmccall/home-ops
    allowedBaseBranches: [main]
  egressProfiles:
    - go-modules
  budgets:
    model.inference:
      maxUnits: 100000
      maxCostMicros: 500000
  resourceBounds:
    max:
      cpu: "2"
      memory: 2Gi
      ephemeral-storage: 4Gi
  maxExecutionDuration: 1h   # optional; omit for no deadline
  retentionTTL: 720h
  maxActiveRuns: 4
  maxModelCallSeconds: 900
```

## Relationships

- referenced by `AgentTemplate.spec.policyRef`
- evaluated when a run is admitted
- consulted again by the shared gateway before each semantic or MCP operation during an active run

## Policy changes and denials

Policy changes affect later gateway decisions for active runs. Deleting an
AgentPolicy fails every non-terminal run whose template currently references
it, running ones included, with `PolicyNotFound`, and stops their sandboxes. A denied request
returns a structured denial to the sandbox. The gateway does not widen access to
make the request succeed.

All applicable checks must pass: network restrictions, run identity, requested
capabilities, current policy, run status, operation scope and upstream
restrictions. Policy controls retention and lifetime. Task text cannot change
them.

## Concurrent runs

`spec.maxActiveRuns` is optional and must be from 1 to 10000. It caps how many
AgentRuns admitted under this policy can be `Admitted` or `Running` at once.
Omit it for no per-policy limit; the default install sets no limit. Templates
that reference the same policy share its cap. Zero is not accepted here,
whereas a budget limit set to `0` leaves that dimension uncapped and `--max-active-runs=0` means no
cluster cap.

A run that would exceed the cap stays `Queued` with `Ready` reason
`WaitingForConcurrencyCap`; it is never denied. Its message names the cap,
for example `AgentRun is held by a concurrency cap: policy cap 1 (AgentPolicy
sre) reached`. A run counts against the policy recorded in its
`status.policyName` when it was admitted. If its template is re-pointed to
another policy while the run is active, the run fails with reason
`PolicyChanged` and the message `AgentTemplate T now references AgentPolicy B,
but this run was admitted under AgentPolicy A; submit a new run`. The gateway
denies the run's new connections at once and closes its open ones within the
[revocation bound](security-hardening.md#protect-transport-and-identities),
under 16 seconds. Permissions and the cap therefore always come from the same
policy. A run admitted before `status.policyName` existed has no recorded
policy: it isn't failed, counts against the policy its template references, and
its new connections are checked against that policy. Queued runs under other policies are not held
behind a full policy. Raising or removing the cap admits waiting runs without
waiting for another run to finish.

Editing `maxActiveRuns` doesn't close a run's open inspected connections at
the gateway, because the cap bounds how many runs start, not what an admitted
run may do. Every other edit to the policy's `spec` still closes them; label
and annotation edits don't. Gateway audit records
keep the `policyGeneration` the connection was admitted under, so after a
cap-only edit they show the earlier generation.

A policy edit can end an admitted run. The controller re-evaluates every
non-terminal run against the live policy, so an edit that makes a run
inadmissible fails it with the denial reason: removing a capability it
requested, dropping an egress profile its template selects, lowering a resource
bound below its runtime, or leaving a requested package or MCP capability
without a valid scope. Removing the last GitHub repository does not end an
active run, though a new run that requests `github.pull_request` is then
denied with `GitHubScopeInvalid`. Narrowing a valid scope, such as removing one MCP tool,
leaves the run running and only changes which of its later requests the gateway
allows. Shortening `maxExecutionDuration` below a run's elapsed time times it
out; adding it to a policy that had none gives its running runs a deadline
counted from when each started. See [policy edits](agentrun.md#policy-edits) in the AgentRun reference. Other
edits leave the run `Running` with `Ready` `True`: its open connections close and
its new connections get the edited policy. The only trace is the gateway log
line `Revoked inspected connection`. Read it with
`kubectl logs -n sproozi-system deployment/sproozi-gateway`.

The controller flag `--max-active-runs` sets a separate cluster cap; there is
no cluster cap by default. See
[Limit concurrent runs](../guides/install-from-checkout.md#limit-concurrent-runs)
and the
[concurrency warnings](security-hardening.md#concurrency-and-gateway-capacity).

## Model call deadline

`spec.maxModelCallSeconds` is optional and must be from 1 to 3600. It lowers
the [model call deadline](../../GLOSSARY.md#model-call-deadline), the longest
one model call of a run may stream, counted from when the gateway receives the
call. The gateway's own maximum applies when it is lower or when this field is
unset: 1200 seconds unless the administrator sets
`SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS` on the shared gateway or
`gateway.maxModelCallSeconds` on the home gateway. The field can never raise
that maximum. It also bounds each connection of [remote
control](session-commands.md#remote-control), which the agent then opens again.

At the deadline the stream ends without an error event, and the call is
charged an estimate; see
[long model calls](../guides/model-provider-auth.md#long-model-calls). Editing
`maxModelCallSeconds` is a spec edit, so like any other spec edit it closes the
run's open inspected connections, including a model call in progress.

## Endpoint budgets

`spec.budgets` is an optional map keyed by capability. Omit an entry to leave that
capability's consumption uncapped. `maxUnits` measures tokens for model inference
and requests for the other endpoints: one unit is one tool call on an MCP
endpoint, one workload request on GitHub and one upstream request elsewhere.
An entry must set both
`maxUnits` and `maxCostMicros`; the API server rejects an entry that omits one,
for example `spec.budgets.kubernetes.read.maxCostMicros: Required value`. At
least one of the two must be positive. Set the other to `0` to leave that
dimension uncapped. Each limit can be at most 10^15 (1000000000000000).

The deployed Kubernetes ledger shares accounting across gateway replicas, with
separate accounts for each Run UID and capability. Policy changes do not reset
consumption. Non-model endpoints spend one unit for each request the policy
allows, before its first upstream call; a request the gateway refuses first
costs nothing. A GitHub request is one unit even when the gateway makes more
than one upstream call for it: a pull request create also reads the created
pull request back, and a GraphQL create first resolves its repository, so a
unit stands for up to three GitHub API calls
([ADR 0088](../adr/0088-a-github-unit-is-one-workload-request.md)).

`maxCostMicros` requires trusted endpoint pricing:

- Model inference uses the administrator's pricing table. Cost-bounded OpenAI
  API-key and Anthropic requests need an exact model row with positive input,
  cached-input and output rates before the gateway forwards them.
- Cost-bounded OpenAI requests use `service_tier: default`. The gateway inserts
  it when missing and rejects other tiers. Anthropic has its own standard-tier
  and cache rules, and refuses `context-1m` long-context betas, which the
  pricing table cannot price.
- Other endpoints have no trusted pricing, so they reject a cost limit.
- In ChatGPT-plan mode, set a token limit and `maxCostMicros: 0`.

Token and cost limits are not hard provider-spending ceilings.
[Security hardening](security-hardening.md#model-budgets-are-not-hard-spending-ceilings)
explains how reservations and settlement work and what they miss.
[Model providers](harnesses.md#model-providers) lists the protocol-specific
rules.

Kubernetes namespaces, resources and verbs are checked on each request by the
Kubernetes endpoint. Workload service accounts have no native read bindings.
See [Security hardening](security-hardening.md) for deployment controls.

### Budget answers

A request the budget refuses gets its route's refusal and is recorded with
`outcome` `refused_budget`. So does a managed session's request whose account
the ledger reports absent, for example because its BudgetLedger was deleted:
retrying it would not help. A request whose
[budget ledger](../../GLOSSARY.md#budget-ledger) the gateway cannot read or
write gets 503 `budget_unavailable` on every route and is recorded with
`outcome` `unavailable`; the charge that failed is not made
([ADR 0082](../adr/0082-a-budget-the-gateway-cannot-account-is-answered-503-on-every-route.md)).
Clients that retry server errors, such as the model SDKs the harnesses use,
retry it; retry the request yourself once the ledger is back.

| Route | Budget exhausted, allocation denied or managed account absent | Ledger unavailable |
| --- | --- | --- |
| Any capability, managed allocation missing or exhausted, or its account absent (checked before the handler) | 403, code `allocation_denied` | 503 JSON, code `budget_unavailable` |
| `model.inference` | 429, type `budget_error` (OpenAI code `budget_exhausted`); too many pending calls: 429, type `rate_limit_error` (OpenAI code `too_many_pending_calls`) | 503 JSON, code `budget_unavailable` |
| `packages.install`, `network.egress` | 429, text with the budget's message | 503 text |
| `github.pull_request` | 403, text with the budget's message | 503 text |
| `kubernetes.read` | 403 `kubernetes request denied`; on `/mcp`, the tool error `kubernetes request denied or failed` | 503 text, also for an `/mcp` tool call |
| `mcp.<name>` | 403 `MCP allocation denied`; a cost cap: 403, text with the budget's message; a tool call: the tool error `MCP authority or budget unavailable` | 503 text, also for a tool call |

The JSON body is
`{"type":"error","error":{"type":"api_error","message":"budget accounting for CAPABILITY is unavailable; retry later","code":"budget_unavailable"}}`,
which OpenAI and Anthropic clients both parse. The text body is
`budget_unavailable: budget accounting for CAPABILITY is unavailable; retry later`.
A model call while the gateway stops gets 503 `gateway_stopping` instead; see
[gateway restarts](../guides/model-provider-auth.md#gateway-restarts).

## Limits

| Field | Limits |
| --- | --- |
| `spec.allowedCapabilities` | 1 to 32 entries. |
| `spec.githubPullRequest.repositories` | At most 64 entries. May be empty, but a run that requests `github.pull_request` then fails at admission. |
| `spec.egressProfiles` | At most 32 entries. May be empty, but a run that requests `network.egress` needs a profile that both the policy and the template name. |
| `spec.mcpServers` | At most 32 servers; each name is a DNS label. |
| `spec.budgets` | At most 32 entries, keyed by a native or `mcp.<server>` capability. |

## Durations

| Field | Default | Limits |
| --- | --- | --- |
| `spec.maxExecutionDuration` | None: no deadline | Optional. When set, greater than zero, with no upper limit; the API server rejects `0s`. Omit it for work its users start themselves and let run; set it on policies for work started on someone's behalf, such as Hermes workflows. A cluster executor still applies its own `maxDuration`, and a session its own deadline. |
| `spec.retentionTTL` | `720h` (30 days) | Greater than zero. A terminal AgentRun is deleted this long after it finished. |

Omit a field to take its default. A Go client using the API types also omits
them when they are unset.

## Package installs

`spec.packagesInstall` lists the exact Python wheels a run may download through
the `packages.install` capability. Nothing outside the list is served.

| Field | Meaning | Limits |
| --- | --- | --- |
| `ecosystems` | Registries this scope covers. Only `pypi` is supported. | Up to 8 entries. |
| `artifacts[]` | The complete set of wheels and their locked dependencies. | Up to 128 entries. |
| `artifacts[].name` | Normalized package name. | 1 to 128 characters, lowercase with `.`, `_` or `-` separators. |
| `artifacts[].version` | Exact PEP 440 version. | 1 to 64 characters. |
| `artifacts[].sha256` | Lowercase hexadecimal SHA-256 of the wheel bytes. | 64 characters. |
| `artifacts[].filename` | Exact wheel filename from registry metadata. | 1 to 255 characters. |
| `artifacts[].dependencies[]` | `name` and `version` of each locked dependency. Each must also appear in `artifacts`. | Up to 64 entries. |
| `allowSourceBuilds` | Must stay `false`: only wheels are supported. | |
| `maxDownloadBytes` | Cap on each wheel and on each index page as the registry sends it, uncompressed. | 1 byte to 1 TiB (1099511627776 bytes). |

```yaml
packagesInstall:
  ecosystems: [pypi]
  maxDownloadBytes: 52428800
  artifacts:
    - name: requests
      version: "2.32.3"
      filename: requests-2.32.3-py3-none-any.whl
      sha256: 70761cfe03c773ceb22aa2f671b4757976145175cdfca038c02654d061d6dcc6
      dependencies:
        - {name: idna, version: "3.10"}
    - name: idna
      version: "3.10"
      filename: idna-3.10-py3-none-any.whl
      sha256: 946d195a0d259cbba61165e88e65941f16e9b36ea6ddb97f00452bae8b1287d3
```

The example locks two wheels, which
`pip install --no-deps requests==2.32.3 idna==3.10` installs. `requests` also
needs `certifi`, `charset-normalizer` and `urllib3` to run, and pip stops at the
first of them when `--no-deps` is absent. To install a package with its
dependencies, lock a wheel for every package pip resolves.

For a project's index page, the gateway fetches the registry's page and serves
its own in place of it, with only the locked wheels on it:

- Other releases, source distributions and any other link are left out. So are
  the attributes that offer separate metadata files, which are not served. The
  Python version requirement and the yanked mark are kept. pip installs a
  yanked wheel only when its version is pinned with `==`.
- A locked wheel that the registry does not list is left out. When none is
  listed, the request gets a 404.
- When the registry's link to a locked wheel has another digest, or leads
  anywhere but `pypi.org` or `files.pythonhosted.org` over HTTPS, the whole page
  is refused with a 502.

Set `maxDownloadBytes` for the index pages as well as the wheels. The page of a
project with many releases can be larger than its wheels: in December 2026 the
page was 8 MB for `pydantic-core` and 26 MB for `ddtrace`.

## Named MCP capabilities

Allow `mcp.<server>` and provide an explicit `spec.mcpServers[server].tools`
map. Optional `arguments` restrictions use JSON Schema to limit tenants,
repositories or other inputs. The gateway checks these rules as well as the
provider's discovered input schema. Missing tools or invalid restrictions deny
the run at admission or the request at the gateway. One MCP budget unit means
one attempted tool invocation; discovery is bounded but uncharged. Provider URLs
and credentials belong to gateway registration, not policy or run input. See
[configured MCP capabilities](configured-mcp.md) for examples, schema bounds and
transport limits.
