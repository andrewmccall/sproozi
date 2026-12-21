# Sproozi terms

These are the words the documentation uses, one per concept. Where code, flags
or older records still use another word, it is listed as "also seen as". For
examples and a reading path, see [core concepts](docs/explanations/core-concepts.md).

## The agent and where it runs

### Harness

The existing agent program that Sproozi launches: Codex, Claude Code, OpenCode,
Hermes or GitHub Copilot CLI. The harness runs the conversation and its tool calls; Sproozi
supplies the environment and access. Selected by `clientConfig.harness`.
Also seen as: client, native client.

### AgentRun harness

A harness that `AgentRuntime.spec.clientConfig.harness` can select. Sproozi
renders its MCP configuration, including the `sproozi` control connection,
into each run's contract. Every registered harness is one; see the
[harness selectors](docs/reference/harnesses.md#harness-selectors).

### Managed harness

An AgentRun harness that is also a native kind for managed sessions
(`sproozi run`, `stop`, `resume`, `move`): Sproozi supervises its terminal,
observes completed turns and checkpoints its conversation. Codex, Claude
Code and GitHub Copilot CLI. Also seen as: native harness.

### Managed kind

The value that names a [managed harness](#managed-harness) in a launch, a
session and a checkpoint (`harness.NativeKind` in code), equal to its
selector, such as `codex` or `claude-code`. Each has a constant in
`internal/harness/native_kind.go`. Also seen as: native kind.

### Supervisor

The trusted `native-session` command that runs a managed harness on a
terminal inside its sandbox, as the only child of the agent container's
PID 1, which reaps what the harness leaves behind
([ADR 0094](docs/adr/0094-the-agent-containers-pid-1-reaps-and-the-supervisor-is-its-child.md)). It takes the
control actions (`configure`, `activate`, `gate`, `status`, `quiesce`,
`attach`), stops the harness at the execution deadline, and writes an exit
report when the harness ends without a graceful stop. Its lifecycle is one
declared state, though it stores nothing; see
[ADR 0058](docs/adr/0058-lifecycle-records-declare-states-and-transitions.md).
It is not the terminal it runs the harness on (`nativepty.Supervisor`, the
"terminal supervisor" of ADR 0061), and not a managed session.
Also seen as: native supervisor.

### Run contract

The immutable ConfigMap Sproozi writes for each AgentRun and mounts read-only
at `/etc/sproozi/contract`: the run's task, its harness's MCP configuration,
the Sproozi integration files and its launch files. Also seen as: contract,
agent contract.

### Launch file

A file the [harness registry](docs/contributing/add-a-harness.md) adds to the
run contract for the harness's launch command, such as `opencode-launch.py` or
an MCP bridge.

### MCP bridge

A launch file that gives a harness without its own MCP client the run's MCP
connections, including `sproozi`. See
[ADR 0039](docs/adr/0039-one-harness-registry-and-the-mcp-requirement.md).

### Completion adapter

A launch file that runs a harness's client and sets the `agent` container's
exit status from the client's native result, for a client that can exit zero
after a failure, such as `opencode-launch.py` and `hermes-launch.py`. It may
also write the termination-file envelope. See
[completion and result](docs/contributing/add-a-harness.md#completion-and-result).

### Termination-file envelope

The small JSON document, `{"version":"sproozi.run-result/v1","runUID":...,"result":{...}}`,
an `agent` container writes to its termination message file to return a final
answer for its AgentRun. See
[retained final answers](docs/reference/agent-contract.md#retained-final-answers).

### Inspection CA

The private certificate authority the gateway uses to issue certificates for
the outside services it inspects. Sandboxes trust it through their trust
bundle, so their TLS connections terminate at the gateway. Also seen as:
gateway CA.

### Guard test

A Go test that compares two places that must agree, such as the harness
registry and the CRD enum, and fails naming the file to change. The
[bridge hook](#bridge-hook) is one.

### Bridge hook

The guard test that runs each registered [MCP bridge](#mcp-bridge) against a
fake MCP server and requires it to load every connection, call `diagnose` and
refuse to start without `sproozi`. See
[Add a harness](docs/contributing/add-a-harness.md#writing-an-mcp-bridge).

### Managed wiring

The per-kind code a [managed harness](#managed-harness) needs beyond its
registry facts: its [conversation state](#conversation-state), its
[supervisor adapter](#supervisor-adapter) and its native configuration check.
Guard tests require each one; see
[ADR 0072](docs/adr/0072-the-managed-harness-contract.md).

### Conversation state

What a stop reads of the [chat](#chat) that was open: its thread, final turn
and whether that turn ended, and a task's final text. The
[checkpoint](#checkpoint) saves the chat files themselves. Each kind's state
type implements `harness.ConversationState`, and its registry entry reads it
(`CaptureState`). Also seen as: native state (in older records;
`NativeState` in code is the supervisor's lifecycle state).

### Chat

One conversation of a managed harness, as its client keeps it in files below
the agent's home: Codex's rollouts, Claude Code's transcript with its
subagents and tool results, Copilot's session folder. A session holds every
chat its agent wrote, and the one that was open is the one a resume opens.
Each registry entry names its chat files (`Chats`). See
[ADR 0103](docs/adr/0103-a-saved-session-holds-every-chat.md). Also seen as:
thread (the client's own word, and `threadId` for the open one).

### Supervisor adapter

The per-kind part of the [supervisor](#supervisor): one entry in
`nativeAdapters` (`cmd/native-session/launch.go`) holding the functions that
prepare a managed harness's launch, observe the turn a stop may end at, describe what
a graceful stop waits for and stop it. Every function is required unless the
guard names it optional. Also seen as: native adapter.

### Deterministic provider

A test model provider that returns scripted replies instead of running a
model, so a test of a real client through the gateway gives the same result
every time. Evidence recorded with one shows Sproozi's behaviour, not a real
model's. Also seen as: fixture provider, stand-in provider.

### Envtest

The controller-runtime test environment that runs a real Kubernetes API server
and etcd without a cluster; the `test/` integration tests use it.

### Sandbox

The isolated environment a harness runs in. On Kubernetes it is a disposable
Pod in `sproozi-agents` with its own run identity, NetworkPolicy and input
contract; on Docker it is a controlled container. It is not the `Sandbox`
resource from the Kubernetes Agent Sandbox project; see
[cluster dependencies](docs/reference/dependencies.md).
Also seen as: agent Pod (the Kubernetes form), worker Pod.

### Gateway

The trusted proxy that every request from a sandbox to an outside service goes
through. It holds service and gateway-held provider credentials, forwards a
harness's own sign-in only to its provider, identifies the run and checks each
request against current policy. See
[capabilities and gateways](docs/explanations/capabilities-and-gateways.md).

### Gateway forwarder

The loopback proxy a managed session's supervisor runs on Kubernetes. The
harness's `HTTPS_PROXY` points at it with a secret made for that launch, and
it opens each tunnel to the [gateway](#gateway) with the projected token read
at that moment, so the token never enters the harness's environment and a
session outlives any one token. See
[ADR 0056](docs/adr/0056-whoever-starts-work-sets-its-deadline.md).

### Outgoing proxy

The operator's HTTP proxy that a [gateway](#gateway)'s own connections go
through, named by `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` in the gateway's
environment. It is not the gateway acting as a sandbox's proxy, and not the
[gateway forwarder](#gateway-forwarder). See
[gateway proxy settings](docs/reference/required-secrets-and-config.md#gateway-proxy-settings).

### Harness sign-in

A harness's own credential for its model provider, such as a Claude or ChatGPT
subscription sign-in or the person's own key, which the harness obtains and
refreshes itself. The gateway forwards it to that provider's routes, still
inspecting and counting each call, and refuses it elsewhere. The alternative is
a gateway-held credential: an API key, a sign-in token or a ChatGPT plan
sign-in that the gateway attaches itself. See
[ADR 0047](docs/adr/0047-harnesses-sign-in-to-their-own-model-providers.md).
Also seen as: harness-held credential, own sign-in, workload credential.

### Login store

Where a harness's own sign-in lives, outside every session: a Docker volume on
your machine, or a PersistentVolumeClaim on Kubernetes. Each
[named login](#named-login) has one, and on Kubernetes each namespace has its
own. The supervisor keeps it and the harness's login file the same while the
harness runs, so every session of the login shares it. For Claude Code it also
holds a short record of the signed-in account. It never enters a checkpoint. See
[how credentials reach an agent](docs/explanations/credentials.md).

### Named login

One of a harness's own sign-ins, such as `work`, chosen with `--login`;
`default` when none is chosen. Each has its own [login store](#login-store),
and logins of different harnesses are separate. A session keeps its login when
it resumes or moves.

### Login volume

The local [login store](#login-store): a persistent Docker volume for one
installation, harness and [named login](#named-login). Only that harness's
agent containers mount it.

### Sign-in relay

The gateway route that passes a harness's own sign-in and token-refresh
requests to its provider unchanged, without charging them, such as
`platform.claude.com` for Claude Code or `auth.openai.com` for Codex. It
audits each request, never its body or tokens.

### Control connection

The `sproozi` MCP server that every execution reaches on its own gateway. Its
`diagnose` tool explains the execution's recent gateway refusals. It needs no
capability and grants none. See
[Sproozi integration and diagnose](docs/reference/sproozi-integration.md).

### Denial journal

The gateway's bounded, in-memory record of each execution's recent refused
requests, kept from its audit records. `diagnose` reads it.

### Outcome

How the gateway's audit record says one request ended: `served`,
`refused_request`, `refused_policy`, `refused_budget`, `unavailable`,
`upstream_failed`, `cancelled`, or `unrecorded` when the handler wrote no
record and the dispatcher wrote one for the route. Recorded as `outcome`,
beside `allowed`. See
[audit records](docs/reference/gateway-certificates.md#audit-records).

### Route admission

What a gateway route declares about who admits its requests: the dispatcher
for its capability (`AdmitCapability`), or its handler for a capability it
selects from the request (`AdmitSelected`, named MCP). The gateway refuses to
start with a route that has a handler and no valid declaration, and refuses a
request to one. See
[ADR 0070](docs/adr/0070-gateway-routes-declare-admission-and-requests-record-one-decision.md).

### Sproozi integration

What Sproozi adds to every harness it launches: environment instructions, the
`sproozi-access` skill and the control connection. It is guidance, not
authority. Also seen as: managed harness configuration.

### Profile

Your own instructions and skills, in the `profile` folder beside the home
configuration (`~/.sproozi/profile` for a local installation), that every
managed Codex, Claude Code and Copilot session receives after the Sproozi integration.
Like the integration, it is guidance, not authority. See
[Profile](docs/reference/profile.md). Also seen as: shared agent files, agents
directory, user preferences.

### Inspected connection

One CONNECT tunnel from a sandbox whose TLS the gateway terminates and checks.
Every connection the gateway admits is inspected. An execution can hold 16 at
once by default, or the gateway's connection limit if that is lower, set by
`SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION`, whose name says sessions but
which counts inspected connections. Each lasts at most 5 minutes, and each
request on it must finish 10 seconds before it closes, except a model call,
which keeps the connection open until its model call deadline. That lifetime
applies to the connection, not to the user's session, which continues over new
connections. The gateway connection limits that bound these are separate from
admission. See
[transport limits](docs/reference/security-hardening.md#protect-transport-and-identities).
Also seen as: gateway session, inspected session.

### Capability

A named kind of access a run can request, such as `kubernetes.read`,
`github.pull_request`, `model.inference`, `network.egress` or `mcp.<server>`.
Policy decides whether it is allowed and sets its limits. See
[permissions and capabilities](docs/reference/permissions-and-capabilities.md).

### Semantic tier

The most precise of the gateway's three kinds of check. The gateway
understands the service and checks each resource and action, such as reading
Pods in one namespace or opening a pull request from the run's own branch.
Kubernetes reads, GitHub pull requests and the native Kubernetes MCP tool use
it. The tiers describe what the gateway understands, not levels of permission. See [capabilities and gateways](docs/explanations/capabilities-and-gateways.md#mental-model).

### Protocol tier

The middle kind of gateway check. The gateway understands the protocol but not
the service: for configured MCP servers it allows only the tools the policy
names, with their argument restrictions, but cannot know what a tool does. See
[configured MCP](docs/reference/configured-mcp.md).

### Destination tier

The least precise kind of gateway check: the gateway allows HTTPS to an exact
host and port from an egress profile and does not check what is sent.
*Destination-tier fallback* is reaching a host through such a profile when no
stronger check applies; the gateway refuses it for hosts a stronger tier owns,
such as a registered MCP provider, so a denied MCP call cannot be made directly.

### Provider authority

The host and port of a registered MCP server, such as `mcp.deepwiki.com:443`,
written one canonical way: lower-case, internationalized names in their ASCII
(IDNA) form and an explicit port. The gateway reserves it so only the MCP
bridge reaches that server.

### GitOps

Deploying from files kept in a Git repository: a tool such as Argo CD or Flux
applies whatever the repository holds, so changes go through Git rather than
`kubectl` commands. Where these docs change an installed object with
`kubectl`, a GitOps user makes the same change in their files instead.

### Overlay

A kustomize directory that starts from other manifests and changes them, for
example to set a namespace, an image or a ConfigMap's contents, without
editing the originals. The release's `quickstart-*` directories are overlays.

### Budget

A usage limit for one capability in one run, set in `AgentPolicy.spec.budgets`:
tokens or requests (`maxUnits`) and cost (`maxCostMicros`). On the
[service](#service), the budget is the execution's [allowance](#allowance), set by
the service's `allowances` configuration; the gateway charges both the same way,
and its messages say "budget" for both. Budgets are not hard spending
ceilings; see
[security hardening](docs/reference/security-hardening.md#model-budgets-are-not-hard-spending-ceilings).

### Budget ledger

The durable record of one run's usage for one capability: units and cost used,
amounts reserved and the [leases](#lease) that cover them. On Kubernetes each
ledger is a [BudgetLedger](#budgetledger) resource in `sproozi-system`; the
gateway deletes it once the run is gone, it is settled and it has not been
written for `BUDGET_LEDGER_RETENTION` (seven days by default). The local
service keeps ledgers in files. A request whose ledger the gateway cannot read
or write is answered 503 `budget_unavailable` on every route, never as an
exhausted or denied budget; one whose managed account the ledger reports
absent is refused. Also seen as: ledger, budget ConfigMap (the
earlier storage).

### Allowance

The total usage limit, per capability, granted to one execution and shared by
all of its visits. For local executions it comes from the service's
`allowances` configuration. A move doesn't refill it; a new execution gets a
fresh one. A local model allowance may have no limit, which still counts
usage ([ADR 0051](docs/adr/0051-interactive-sessions-may-run-without-a-model-budget.md)).

### Reservation

The usage the gateway holds back from a budget for one model call before
forwarding it, then settles against the usage the provider reports or an
estimated charge. It is a bounded reservation when the request allows one, and
otherwise all remaining units and cost. A part of the budget with no limit
reserves nothing that can be charged. The ledger records every reservation
as a [lease](#lease) until its call settles.
Write "charges the whole reservation"
for what happens to an unverifiable call or a budget cut.
Also seen as: forfeit, charged in full (charging the whole reservation).

### Bounded reservation

A reservation sized from the request itself: its bytes, plus a fixed allowance
for the provider's hidden tool prompt when it carries tools, plus its output
bound in units and, under a cost limit, that input at the highest input rate
plus the output bound at the output rate. Only a self-contained request whose
content is all text, with an output bound and no provider-run tools, gets one,
such as a Claude Code text request with `max_tokens`. An image, document,
audio, a Responses reasoning item, an Anthropic-defined tool or an unknown content
kind makes the call an [unbounded call](#unbounded-call). Bounded calls from one run can run in parallel. See
[reservations and parallel calls](docs/guides/model-provider-auth.md#reservations-and-parallel-calls).

### Unbounded call

A model call without a bounded reservation, because its request has no output
bound, has content that isn't text, references input the gateway can't size
or enables a provider-run tool.
It reserves all remaining units and cost, runs alone and can meet a budget
cut, unless its request references input the gateway can't size: such a call
is never cut. Under an allowance with neither limit it reserves nothing and
runs alongside other calls. Every Codex and ChatGPT-mode call is unbounded. Unrelated to the
`bounded` field of a home allowance, such as `"units": {"bounded": true,
"value": 5000000}`, which says only whether that dimension has a limit.

### Estimated charge

What the gateway charges a model call interrupted after the provider received
the whole request, before or after its response headers, such as by Esc, the
model call deadline or a provider failure: input from Anthropic's reported
usage or the request bytes ÷ 4, plus output as the larger of the visible
output bytes, counted as one token each, and 250 tokens per second, capped at
the output bound and the reservation, and never less than the output
Anthropic's stream has reported so far. Anthropic's exact output replaces this
once a `message_delta` with a `stop_reason` reports it. Calls refused before inference or while
waiting for their budget, calls whose request never fully reached the
provider and calls the provider answers with an error are free; see
[calls that aren't charged](docs/guides/model-provider-auth.md#calls-that-arent-charged).
It can differ from the provider's bill either way. Audited as `usageSource` `estimated`. See
[interrupted calls](docs/guides/model-provider-auth.md#interrupted-calls).

### Lease

The ledger's durable record of one pending [reservation](#reservation), kept
for every reservation from when it is made until its call settles or is
released: model calls and GitHub, package, Kubernetes, egress and MCP
requests alike. A model call's lease expires at its model call deadline plus 5
minutes and carries a [recovery charge](#recovery-charge); any other request's
lease expires at its request deadline plus 5 minutes and charges the whole
reservation. A lease that outlives its call, because its gateway was killed,
its drain ran out of time or its settle failed, is abandoned; after its expiry
the next reservation or seal on the account, or a periodic sweep, settles it.
A recovery never recreates a deleted account. An account holds at most 64
leases, so at most 64 of its calls can be pending at once; one more model call
gets a 429 with code `too_many_pending_calls` (the code is in the OpenAI body
only; the Anthropic body has the type `rate_limit_error` and no code). See
[gateway restarts](docs/guides/model-provider-auth.md#gateway-restarts).

### Recovery charge

What the ledger charges an abandoned [lease](#lease) once it expires: the
request bytes ÷ 4 at the plain input rate, plus the whole model call deadline
at 250 output tokens a second, capped at the output bound and the
reservation, or the whole reservation when the request references input the
gateway can't size or enables a provider-run tool. It is an estimate, fixed when the call reserves. Unlike an
[estimated charge](#estimated-charge), it knows nothing of how the call went:
no reported input or output, no visible output and no elapsed time, so it
charges the whole deadline even for a call that ended sooner. The recovery is
saved in its own update before the reservation or seal that found it, so it
persists even if that fails, and only then logged as `Settled abandoned model
reservation`, with no audit record.

### Unverifiable call

A model call whose usage the gateway can neither read from the provider nor
estimate: an interrupted request that references input the gateway can't
size or enables a provider-run tool, a response with an event over the 8 MiB parse limit, or, under a cost
cap, one that reports a cost category the administrator didn't price. The
gateway charges the whole reservation. See
[unverifiable calls](docs/guides/model-provider-auth.md#unverifiable-calls).

### Budget cut

The gateway ending an unbounded streaming model call whose observed usage, its
input plus its visible output bytes ÷ 4, or its reported output if more,
reached its reservation, or, under a cost cap, has tokens the administrator's
pricing has no rate for. Unlike an
estimated charge, which counts each visible byte as one token, the cut divides
visible bytes by 4. Bounded calls are never cut, and neither are unbounded
calls whose request references input the gateway can't size. The harness receives the
protocol's error event with `model budget exhausted: the call reached its
reservation`, and the gateway charges the whole reservation. Elapsed time
doesn't count towards a cut. See
[budget cut](docs/guides/model-provider-auth.md#budget-cut).

### Model pass

One run of a model inside a single model call. Anthropic can make several for
one request, such as a compaction, an advisor or a fallback, and reports each
as an entry of `usage.iterations`. The gateway charges their sum. See
[calls that make several passes](docs/guides/model-provider-auth.md#calls-that-make-several-passes).
Also seen as: iteration, attempt (the provider's words).

### Model call deadline

The longest one model call may stream, counted from when the gateway receives
it: 20 minutes by default, set by `SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS` or
the home configuration's `gateway.maxModelCallSeconds`, and lowered per policy
by `AgentPolicy.spec.maxModelCallSeconds`. A call can outlive the connection
that carries it, up to this deadline. See
[long model calls](docs/guides/model-provider-auth.md#long-model-calls).

### Drain

What a gateway does when it stops on purpose: on SIGTERM the shared gateway,
and the service when it closes, refuses new model calls with a 503
(`gateway_stopping` in the OpenAI body; the Anthropic body has the type
`server_error` and no code), ends every call in flight with `endReason`
`gateway_restart` so each settles its reservation, and waits up to 30 seconds
(10 for the service) before it exits. A call the provider had received is
charged as interrupted, usually an [estimated charge](#estimated-charge). A
call still waiting for its budget, not yet fully written or still waiting for
its response headers gets the same 503; the first two are free. Anything still unsettled is left as
an abandoned [lease](#lease). See
[gateway restarts](docs/guides/model-provider-auth.md#gateway-restarts).

## Kubernetes resources

### AgentRuntime

Administrator-owned configuration for how the agent runs: image, command,
resources, security settings and gateway endpoint. See
[AgentRuntime](docs/reference/agentruntime.md).

### AgentPolicy

Administrator-owned rules for capabilities, resource access, budgets and
duration. See [AgentPolicy](docs/reference/agentpolicy.md).

### AgentTemplate

A named type of task that selects a runtime and a policy and supplies trusted
instructions. See [AgentTemplate](docs/reference/agenttemplate.md).

### AgentRun

One request to run a task through an AgentTemplate, with an explicit list of
requested capabilities. Also called a run. See [AgentRun](docs/reference/agentrun.md).

### BudgetLedger

The custom resource that holds one [budget ledger](#budget-ledger) on
Kubernetes. The gateway and, for managed sessions, the cluster executor write
it; users never create one. See [BudgetLedger](docs/reference/budgetledger.md).

### Admission

The check Sproozi makes before a run, or a visit, starts: the requested
capabilities, resources and deadline must fit current policy. For an
AgentRun, admission also needs room under any concurrency cap.

### Active run

An AgentRun in phase `Admitted` or `Running`. Active runs count against
concurrency caps; a `Queued` run does not.

### Concurrency cap

An optional limit on how many active runs there can be at once: across the
cluster, set by the controller flag `--max-active-runs`, or under one policy,
set by `AgentPolicy.spec.maxActiveRuns`. A run held by a cap stays `Queued`
with reason `WaitingForConcurrencyCap`. There is no cluster cap by default, and
a policy has no cap unless it sets one. Write "cluster cap" for the first and
"policy cap" for the second. Also seen as: slot, active-run slot, max active
runs, global cap.

## Sessions and continuing work

### Session

A Sproozi record that tracks one harness's [chats](#chat) and its Git workspace
across executions. Its `id` is stable. The open chat's own ID (`threadId`) is
separate, and can change at a stop when the person opened another one, as with
`/clear`. Also seen as: Sproozi session. When "native
session" means the harness's own conversation, write "harness conversation".

### Managed session

A session whose harness is a [managed harness](#managed-harness), started and
continued with `sproozi run`, `stop`, `resume` and `move`. Sproozi runs the
harness's own terminal in the sandbox with the administrator's launch settings
(`clientConfig.nativeSession` in an AgentRuntime), observes completed turns and
checkpoints the conversation. On Kubernetes its AgentRun uses an
administrator-owned AgentTemplate annotated `sessions.sproozi.com/managed`, and
the run is admitted only when it matches its
[session registration](#session-registration). Also seen as: native session,
managed native session.

### Session registration

The trusted record of one managed session's visit on Kubernetes: a ConfigMap
named `sproozi-session-` plus a hash of the run name, in the run's namespace.
Only the cluster executor writes it. It fixes the session, execution epoch,
harness, principal, template and instructions digest, intended run name,
original deadline, allowance ceilings and starting checkpoint, and records the
bound run and Pod, the visit's phase and, after a stop, the checkpoint and
finalized usage. The controller and the gateway read it live and refuse a run
that doesn't match it (`SessionBindingRejected`). It carries the label
`sessions.sproozi.com/registry=true` and is not yet removed automatically.
Also seen as: registry record, session registry record.

### Retained record

The cluster executor's private file for one Kubernetes visit, beside its
[session registration](#session-registration): the exact launch, the
registration's reference and what a stop or cancellation has established so
far (a quiet source, an exit, a turnless visit, a fenced writer, the kept
output) or an aborted preparation. It stores no phase. Its facts are checked
against each other on every load and save, and against the registration
once it exists; see
[ADR 0066](docs/adr/0066-a-contradicted-retained-record-refuses-work-and-never-blocks-an-end.md).
Also seen as: `retained`.

### Harness conversation ID

The harness's own ID for its conversation, shown as `threadId` in session
records. Sproozi resumes the harness conversation by this ID; it is separate
from the session `id`. Write "harness conversation ID (`threadId`)". Also seen
as: native UUID, conversation ID, harness conversation UUID.

### ChatGPT credential

The renewable OAuth sign-in to a ChatGPT plan that the gateway uses for model
requests in `chatgpt` mode, saved locally as `chatgpt-session.json` and then
held in a Kubernetes Secret. One active gateway owns it. It is not a
[session](#session); write "ChatGPT sign-in" or "ChatGPT credential". See
[model provider authentication](docs/guides/model-provider-auth.md).
Also seen as: ChatGPT session.

### Refresh hold

The 10 seconds after a transient failure to refresh the
[ChatGPT credential](#chatgpt-credential) during which the gateway sends no
further refresh for it; the first model request after the hold tries again,
and until 30 seconds before the access token expires requests still use
it. A refused refresh
(`invalid_grant`: the provider rejected the refresh token) is not held but
remembered until an administrator signs in again or the gateway restarts.
Neither waits on time: a new sign-in ends both within the 10-second reload
interval. See
[ADR 0069](docs/adr/0069-a-failed-chatgpt-refresh-is-remembered.md). Also
seen as: refresh backoff, failed-until state.

### Execution

One approved period of work on a session, with its own permissions, allowance
and [execution deadline](#execution-deadline). `resume` starts a new execution;
`move` keeps the current one. Its ID is `executionId`. Also seen as: Sproozi
execution.

### Execution deadline

The wall-clock instant at which an execution stops, or none. Whoever starts the
work sets it: `sproozi run` and `resume` take `--max-duration DURATION|none`,
otherwise the session's earlier choice, otherwise the home's `maxDuration`,
otherwise none. A cluster executor's `maxDuration` and an AgentPolicy's
`maxExecutionDuration` cap it when set and refuse an execution without one. A
move keeps it. A set deadline is reached at its instant, not after it. Once
it passes, nothing starts, but no state waits on it to end: a start or move it
overtakes ends with the execution idle and its last checkpoint kept. On
Kubernetes an interactive session's sandbox, and on Docker its checkpoint
helper, stays up to 5 minutes longer, with its agent stopped, so its work can be
saved
([ADR 0100](docs/adr/0100-an-expired-cluster-session-is-saved-before-its-sandbox-goes.md)). See
[ADR 0056](docs/adr/0056-whoever-starts-work-sets-its-deadline.md) and
[ADR 0060](docs/adr/0060-no-state-waits-on-a-deadline-to-end.md). A
session stopped at its deadline keeps its files and conversation, with an
unfinished last turn marked as interrupted
([ADR 0101](docs/adr/0101-a-deadline-saves-the-work-as-it-was.md)). Also seen
as: original deadline, session deadline.

### Placement

Where an execution runs: local Docker, managed by this machine's service, or a
Kubernetes cluster reached through a cluster executor.

### Cluster

Where a session runs when it isn't on this machine: a Kubernetes cluster with a
[cluster executor](#cluster-executor). `--cluster` selects one, and `--local`
this machine. Also seen as: remote.

### Remote

Controlling a session from a phone or a browser, as agent vendors use the word.
It doesn't say where the session runs; that is [cluster](#cluster)
([ADR 0097](docs/adr/0097-cluster-says-where-remote-says-who-controls.md)).

### Remote control

A harness's own connection to its vendor, through which a person follows and
prompts a running session from the vendor's phone or web app. The person
switches it on for one session with `sproozi remote` or `--remote`, and the
gateway then serves the harness's requests for it, for that visit only. Codex
also needs a [pairing code](#pairing-code) once for each phone
([ADR 0098](docs/adr/0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)).

### Pairing code

A short-lived code from a harness's vendor that lets one phone control a
login's sessions. `sproozi remote` and `--remote` make and print a new one for
Codex. It is a secret until it expires, and Sproozi doesn't store it.

### Visit

One stay of an execution at one placement. Each `move` ends one visit and
starts another, with fresh admission, gateway access and a new sandbox. The
execution's deadline and allowance carry across visits. Its ID is
`allocationId`. Also seen as: allocation.

### Execution journal

The service's trusted record of one [execution](#execution): its visits,
pending operation, cancellation intent, allowance and phase (`idle`,
`preparing`, `activating`, `active`, `stopping`, `unknown-stop`,
`unknown-usage`, `cancelling` or `cancelled`). Only declared transitions
change the phase. See
[ADR 0018](docs/adr/0018-coordinator-owns-every-visit.md) and
[ADR 0058](docs/adr/0058-lifecycle-records-declare-states-and-transitions.md).
Also seen as: `session.Record`.

### Lifecycle record

A trusted record that steps a writer through declared phases: a typed phase
validated on load and save, a `(from, event) → to` table that says which events
the deadline refuses, and one apply function used by live code and recovery.
The execution journal, the Docker placement record, the Docker gateway grant
and the Kubernetes session registration are lifecycle records. See
[ADR 0058](docs/adr/0058-lifecycle-records-declare-states-and-transitions.md).

### Ended turn

A turn the harness's own state records as over: completed, failed (a provider
error, a rejected key, a spent budget) or interrupted. A completed turn is an
ended one without an error. A turn whose model call the harness is still
retrying has not ended. `stop` waits for the turn to end, and for a task's to
complete. See
[ADR 0035](docs/adr/0035-bounded-graceful-stops-and-settled-input.md#amendment-an-ended-claude-code-or-copilot-turn-is-a-stop-boundary-2026-12-19).

### Turnless visit

A first visit whose harness never started a conversation: no prompt was
submitted, or, for Claude Code, every prompt ended on a provider error before
any turn completed. `stop` ends it without waiting for a turn and keeps no
checkpoint; the session keeps the workspace it started from. See
[ADR 0032](docs/adr/0032-stopping-a-visit-with-no-native-conversation.md).

### Refused start

A move or first visit whose placement can never prepare it, because what it
would start from has ended: a Kubernetes AgentRun that failed, timed out, was
cancelled or deleted, or lost its session registration, before its sandbox Pod
existed. The coordinator ends it as `abandoned`, deadline or none, keeping the
execution's last checkpoint; the placement protocol answers it `refused`. A
queued or quota-blocked run is not refused. See
[ADR 0067](docs/adr/0067-a-start-ends-when-its-run-has-ended.md).

### Exit cause

Why a visit's harness ended without a graceful stop: `exited` (by itself),
`deadline`, `terminated` (its supervisor was told to stop) or `failed` (a
graceful stop failed and the supervisor stopped it). The supervisor decides it
once and writes it in its exit report; only `exited` with a nonzero code makes
a session `failed`. See [exit reports](docs/reference/native-control.md#exit-reports).

### Harness arguments

The user's own arguments for the stock harness, given after `--` on `run` or
`resume`. They belong to that execution, not the session. Sproozi refuses the
ones that would replace a flag it controls. See
[pass arguments to the harness](docs/reference/session-commands.md#agent-arguments).

### Clipboard sequence

A terminal escape sequence in the agent's output that writes or reads the
user's clipboard: OSC 52, kitty's OSC 5522 and iTerm2's pasteboard commands.
Attach drops them; `--allow-clipboard` passes the writes, never the reads. See
[attaching](docs/reference/session-commands.md#attaching).

### Writer

The running sandbox process that can change a session's conversation or
workspace. Before another visit starts, Sproozi must confirm the previous writer
has stopped. Status reports the exact writer as `incarnation`.

### Checkpoint

The saved Git workspace and every [chat](#chat) of a stopped harness, as one
compressed file. It carries work, never permissions, settings or credentials.
What it holds is bounded by the session's volume, and its file by
`maxCheckpointBytes`; what doesn't fit is left out and named. See
[ADR 0103](docs/adr/0103-a-saved-session-holds-every-chat.md).
Also seen as: Sproozi checkpoint, saved session.

### Left-out entry

A working-tree entry, such as a symbolic link or a nested repository, that a
stop's checkpoint does not hold because capture refuses it. The stop succeeds
without it, and `stop`, `status` and `resume` list it. See
[what a stopped visit keeps](docs/reference/native-control.md#what-a-stopped-visit-keeps).
Also seen as: omitted entry (`omitted` in JSON and code).

### Finalized usage

The usage of a stopped writer, recorded so that it can no longer change.
Sproozi needs finalized usage before it captures a checkpoint or starts another
visit. Also seen as: sealed usage, sealed accounting (in ADR 0009 and other
earlier records).

### Workspace revision

The Git commit recorded in a checkpoint. A new session can start from that exact
commit with a clean checkout and a fresh conversation. See
[Projects and workspace revisions](docs/reference/projects-and-revisions.md).

### Cluster work

A session that a cluster executor runs in a Kubernetes sandbox and keeps in its
catalogue after the sandbox stops. It starts from `sproozi run --cluster` or a
persistent assistant's request. Once the writer has stopped, usage is finalized and the
checkpoint is stored, its phase is `retained`: it can seed fresh work at its
workspace revision, or be pulled to this machine and resumed there. Its other
phases are the same words this machine's sessions use, such as `stopping` and
`unknown-stop`, plus `exporting` and `pulled` while and after a pull. See
[Run a task in a cluster, then resume it locally](docs/guides/portable-workflows.md).
Also seen as: remote work, retained work, work session.

### Project

An administrator-configured group of retained sessions with an approved
template, capability limits and explicit membership. See
[Projects and workspace revisions](docs/reference/projects-and-revisions.md).

## Owners and services

### Owner

This machine's service or a cluster executor: whichever's catalogue holds a
session. Only the owner starts, stops or hands over that session's executions,
and both kinds of owner drive them through the same execution journal
([ADR 0057](docs/adr/0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md)).
The owner is not the placement: this machine stays the owner when `move
--cluster` runs an execution in Kubernetes. A successful `pull` transfers
ownership from a cluster executor to this machine, one way, and the cluster
executor then refuses every other machine's. Catalogue rows
report it as `ownership`: `local` when this machine owns the session,
`cluster` when the cluster executor the row came from owns it, or `pulling`
while a pull is unacknowledged. After a pull, the cluster executor still lists a
read-only row in phase `pulled` with `"ownership": "local"`. See
[status and listing output](docs/reference/session-commands.md#status-and-listing-output).
An owner lock is the lock on an owner's state directory that stops a second
process using it.

### Service

The background `sproozi service run` process on your own machine, which
`sproozi service start` and the session commands start for you. It owns local
Docker placements, their gateway and accounting, and the sessions you have
pulled. Commands and output call this machine `local`: `move --local`,
`"executor": "local"`, `"ownership": "local"` and `"placement": "local"`.
Also seen as: home daemon, home, home service (in code, configuration keys and
older records).

### Local installation

The private directory, `~/.sproozi` by default, that `sproozi init`
sets up for the service: its configuration, provider credentials, certificate
authority, journals and profile. `--root` or `SPROOZI_ROOT` chooses another.
See [local installation](docs/reference/local-installation.md). Also seen as:
installation root.

### Trust generation

One certificate authority in the gateway's certificate store. A worker trusts
the generations in the bundle it received at launch; rotation adds a new
generation and retires the old one only after every consumer has the new one.

### Rotation phase

Where the gateway certificate store's rotation is: `single` (one trust
generation, which serves), `prepared` (the old and new generations trusted,
the old one serving) or `switched` (both trusted, the new one serving). It is
derived from which generations are trusted and which serves, and a store whose
record no phase describes is refused rather than repaired; only an explicit
replace moves it on, to a new authority. The certificate
controller's `sproozi.com/rotation-stage` annotation reports it as `none`,
`prepared N to M` or `switched N to M`. Also seen as: rotation stage.

### Certificate controller

The optional `/certificates` program in a Kubernetes installation. It keeps the
gateway's private CA, serving certificate and immutable trust ConfigMaps
without cert-manager. See [Kubernetes installation](docs/reference/gateway-certificates.md).

### Cluster executor

The `session-profile` program, running in a cluster. It serves one
administrator-approved Kubernetes placement, holds that cluster's credentials
and hosts a catalogue of cluster work. A namespace holds one, found by the label
`sproozi.com/remote-executor` on its Service. Its placement name is its name in
commands and session rows. The CLI and this machine's service reach it through
a [context](#context); it accepts a caller as the home principal when Kubernetes
RBAC allows that identity to `use` it. Hermes uses the separate static work
token (`workTokenFile`) for `/work/mcp`. Also seen as: remote executor, profile
service, remote profile, fixed remote profile, work owner, native work owner,
remote work service.

### Home principal token

The bearer token this machine's service and CLI present to a cluster executor:
the token of the [context](#context)'s ServiceAccount, usually `sproozi-cli`.
The executor checks it with a TokenReview and a SubjectAccessReview. It permits
cluster work, moves and pull, unlike the work token. Also seen as: home token,
principal token, profile principal token, profile token, remote token.

### Context

A kubeconfig context through which the CLI and this machine's service reach a
cluster executor: the cluster, the identity signing in to it and the namespace
holding the executor. Without `--context`, the context named `sproozi`, which
signs in as the ServiceAccount `sproozi-cli`; `--context` takes a context name
or a path to a kubeconfig file, whose current context is used, and
`--namespace` overrides the context's namespace. The service records each
executor it reaches, with the files, context and namespace, so it keeps
reaching it after the CLI exits. See
[cluster executor access](docs/reference/cluster-executors.md). Also seen as:
kube context, kubeconfig context, Kubernetes context.

### Executor

The owner whose catalogue a command reads. `local` is this machine's service;
any other name is a cluster executor. Cluster commands select one with
`--context` (a kubeconfig context or file) and `--namespace`. Executor names
are lowercase DNS labels of 1 to 63 characters. See
[cluster commands](docs/reference/session-commands.md#cluster-commands).

### Unrecorded execution

An execution whose journal names a home session that the session's
catalogue entry neither lists nor names as current. Only an interrupted
`resume` leaves one, and the session's next `resume` or `rm` releases it
([ADR 0063](docs/adr/0063-a-session-releases-executions-it-never-recorded.md)).
Also seen as: orphan, orphaned execution.

### Catalogue

The list of sessions that one owner holds. `sproozi sessions` combines this
machine's catalogue with each cluster's. On this machine each session has a
catalogue entry: what the session keeps between its executions and which
execution is current. The session's phase is derived from the entry and that
execution's journal: `importing` until a pull's claim is recorded, `retained`
or `failed` once stopped, and otherwise the execution's own phase. See
[status and listing output](docs/reference/session-commands.md#status-and-listing-output).

### Damaged session

A session on this machine that has lost a file it can't go on without: its catalogue
entry, its execution's journal, or the checkpoint or workspace it starts again from.
One whose file may still be whole is `needs-update` or `unusable` instead, and is never
removed for it. See
[damaged sessions](docs/reference/session-commands.md#damaged-sessions).

### Persistent assistant

A long-running assistant outside Sproozi, currently Hermes, that starts
delegated runs through the task service or a cluster executor's cluster work. It
runs outside the sandboxes it starts and keeps its own model credential and
state ([ADR 0003](docs/adr/0003-persistent-assistants-and-retained-results.md)).
Also seen as: coordinator in older text (the word now means only the
[coordinator](#coordinator) below), Hermes coordinator.

### Coordinator

`session.Coordinator`: the trusted component that owns one protected directory
of [execution journals](#execution-journal) and its placements. It creates an
execution's first visit, prepares and activates each later visit, and handles
stop, move, cancel and recovery through one path, so every
[visit](#visit) goes through it ([ADR 0018](docs/adr/0018-coordinator-owns-every-visit.md)).
The local service and the cluster executor each open one, which is why both
kinds of [owner](#owner) keep the same safety rules
([ADR 0057](docs/adr/0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md)).
It is not the [persistent assistant](#persistent-assistant). Also seen as:
home coordinator, move coordinator.

### Delegated run

An AgentRun that a persistent assistant starts, one per unit of work it delegates.
Delegated runs count against concurrency caps like any other run; the
persistent assistant does not. The example policy and template they use are in
`examples/orchestration/worker.yaml`. Also seen as: delegated task, delegated
job, job, disposable job, worker.

### Task service

The `sproozi-tasks` program: a private MCP service that turns a persistent
assistant's request into a delegated run of a fixed, approved workflow. It keeps the run's
status and final answer, not its conversation or workspace. For a delegated run
that keeps a checkpoint for later resume, the persistent assistant uses
[cluster work](#cluster-work) instead. See
[orchestration](docs/reference/orchestration.md). Also seen as: task API,
bounded task API, disposable-job service, orchestration service.

## Releases

### Release pull request

The one pull request release-please keeps open on `main`, titled
`chore(main): release X.Y.Z`. It adds the next section to `CHANGELOG.md` and
the version to `.release-please-manifest.json`. Merging it tags `vX.Y.Z` and
starts **Releases** ([ADR 0095](docs/adr/0095-releases-come-from-release-please-and-conventional-pull-request-titles.md)).
See [publish a release](docs/contributing/releases.md). Also seen as: release
PR.

### Breaking-change record

The line in a pull request's description that says whether its change to
`api/`, `config/` or `examples/` breaks compatibility:
`BREAKING CHANGE: <what operators must do>` or `Breaking-Change: none`. The
description becomes the merge commit's body, where release-please and the
publish step read it; a release's draft notes can carry it instead. See
[record whether it breaks](docs/contributing/releases.md#record-whether-it-breaks).
Also seen as: breaking-change footer, `Breaking-Change: none` record.
