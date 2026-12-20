# AgentRun

`AgentRun` requests one task through a trusted `AgentTemplate`. It supplies task
text and requested capabilities. The template selects the runtime and policy.

## What it records

- the referenced template
- untrusted task text
- immutable event context
- the explicitly requested capability subset
- cancellation intent
- observed lifecycle and disposable identity

## Key fields

```yaml
spec:
  templateRef:
    name: sre-remediation
  task: Investigate the CrashLoopBackOff incident.
  eventContext:
    namespace: sproozi-demo
    alertname: CrashLoopBackOff
  capabilities:
    - kubernetes.read
    - github.pull_request
    - model.inference
  cancel: false
```

The same immutable capability list can request configured MCP servers, for
example `capabilities: [model.inference, mcp.deepwiki]`. The selected policy must allow
`mcp.deepwiki` and define its permitted tools; the gateway must register `deepwiki`.
The run cannot choose a provider URL, credential file or tool-policy override.
See [configured MCP capabilities](configured-mcp.md).

| Field | Limits |
| --- | --- |
| `metadata.name` | At most 63 characters; it is copied into label values. |
| `spec.templateRef.name` | 1 to 253 characters. |
| `spec.task` | 1 to 16384 characters. |
| `spec.eventContext` | At most 64 keys. Its JSON must not exceed 16 KiB; a larger one fails the run with `InvalidRunInput` before admission. |
| `spec.capabilities` | 1 to 32 entries, no repeats. |

The API server rejects a run that breaks the name, task, key-count or
capability limits when it is created. It cannot check the 16 KiB size of the
event context: the controller does, before admission, so such a run is
created and then fails with `InvalidRunInput`.

## Lifecycle

`AgentRun.status.phase` moves through:

```text
Queued -> Admitted -> Running -> Succeeded | Failed | TimedOut | Cancelled
```

`status.phase` is a selectable field, so the API server can filter on it, for
example `kubectl get agentruns -A --field-selector status.phase=Running`.
Admission reads runs this way, so it never reads finished runs.

While a run is `Queued`, `Admitted` or `Running`, each reconcile re-checks it
against its live template, policy, runtime and session binding. A missing
reference or a policy denial moves it to `Failed`. The runtime's own rules
(`RuntimeInvalid`) are checked only when the run is admitted and just before
its Pod is built, so an edit to its `AgentRuntime` never fails a run that has
its Pod with `RuntimeInvalid` ([ADR 0077](../adr/0077-runtime-rules-gate-the-building-of-a-pod.md)). An edit that also
breaks the policy's resource bounds (a limit removed or raised, a container
added) still fails the run with `ResourceLimitExceeded`. The `Ready` condition holds the reason
and message. A queued run that fails this check is never admitted. Until its
own reconcile fails it, it can briefly hold a place in the admission queue and
delay later runs under the cluster cap. A run whose template or policy is
missing is skipped at once. Deleting an AgentPolicy fails every non-terminal run
whose template currently references it, running ones included, with
`PolicyNotFound`, and stops their sandboxes. If an active run's template is
re-pointed to another policy, the run fails with `PolicyChanged`.

### Admission and concurrency caps

By default the controller admits every queued run that passes these checks, so
any number of runs can be `Admitted` or `Running` at once. Two optional caps
limit that:

- the controller flag `--max-active-runs`, which caps active runs across the
  cluster;
- the policy field
  [`maxActiveRuns`](agentpolicy.md#concurrent-runs), which caps active runs
  admitted under that policy.

Queued runs are considered in creation order, oldest first, with the namespace
and then the name breaking ties. A run whose policy is full is skipped, so it
doesn't hold back later runs under other policies. A run held by a cap stays
`Queued` with reason `WaitingForConcurrencyCap`; it is never denied. When a run
finishes or is deleted, or a policy changes, the controller re-checks every
queued run. See
[Limit concurrent runs](../guides/install-from-checkout.md#limit-concurrent-runs).

### Deleting a run

A run carries the `sproozi.com/agentrun-cleanup` finalizer. When it is
deleted, the controller deletes its sandbox Pod, waits until the Pod has
stopped, removes its contract, NetworkPolicy and ServiceAccount from
`sproozi-agents`, and then removes the finalizer.

If the finalizer is removed by hand, or the run is gone while the controller
is not running, the controller still releases the run's sandbox objects in the
same order. It finds them by the run UID it labelled them with, when the run is
deleted or, for a run deleted while it was down, when it starts. It releases
them only once a live read shows the run is gone or was replaced by a new run
of the same name. Until the Pod stops, it is outside AgentRun concurrency
accounting: it counts against no cap, but still runs within its Pod limits and
any ResourceQuota on `sproozi-agents`, and the gateway refuses its requests. A
managed session's Pod keeps the cluster executor's writer-fence finalizer until
the executor releases it
([ADR 0093](../adr/0093-the-controller-releases-sandbox-objects-of-deleted-runs.md)).

### Policy edits

The controller checks every non-terminal run against its live AgentPolicy on
each reconcile, so an edit can end an admitted run:

- If the edit makes the run inadmissible, the run becomes `Failed` with the
  denial reason from the table below, and its sandbox stops. That happens when
  the edit removes a capability the run requested, drops an egress profile its
  template selects, lowers a resource bound below its runtime's limits, or
  leaves a requested package or MCP capability without a valid scope.
- Removing the last GitHub repository from the policy, or the last egress
  profile from the template, does not end an active run. New runs that request
  the capability are denied.
- Narrowing a valid scope does not end the run. Removing one MCP tool, one
  package artifact or one Kubernetes namespace leaves the run admissible; the
  gateway refuses the run's later requests that the narrower scope no longer
  allows.
- If the edit shortens `maxExecutionDuration` so the run is already past its
  new deadline, the run becomes `TimedOut` with `MaxExecutionDurationExceeded`.

Any other `spec` edit except `maxActiveRuns` leaves the run `Running` with
`Ready` `True`. Its open gateway connections close within the
[revocation bound](security-hardening.md#protect-transport-and-identities), and
its new connections get the edited policy. The only trace is the gateway log
line `Revoked inspected connection`, with `reason="gateway: execution grant
revoked: gateway: the AgentRun's policy, template, capabilities or allocation
changed"`. Read it with
`kubectl logs -n sproozi-system deployment/sproozi-gateway`.

Success uses the process exit of the container named `agent`, after the Pod
becomes terminal. Review a proposed PR separately. See
[agent contract and completion](agent-contract.md).

## Ready condition reasons

Read the reason and message with
`kubectl get agentrun NAME -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'`.
`Ready` is `True` in `Admitted`, `Running` and `Succeeded`, and `False`
otherwise, with one exception: an `Admitted` or `Running` run whose sandbox Pod
could not be created has `Ready` `False`, with reason `QuotaExceeded` or
`SandboxNotCreated`, until the Pod is created.

A cluster executor's session whose run is terminal, cancelled or deleted
before its sandbox Pod exists shows the run's phase, reason and message as
its problem, `it can never start: AgentRun NAME failed
before its sandbox started: REASON: MESSAGE`; a task is then cancelled and an
interactive session retained. A `Queued`, `QuotaExceeded` or
`SandboxNotCreated` run is not ended: a task stays `preparing` with no problem until its Pod runs or its
deadline passes; an interactive session's start gives up waiting after 2
minutes and shows the executor's `unavailable` problem until `recover`
([ADR 0067](../adr/0067-a-start-ends-when-its-run-has-ended.md)).

| Reason | Phase | Meaning | What to do |
| --- | --- | --- | --- |
| `Initialized` | `Queued` | Created and waiting for its first admission check. | Nothing. |
| `WaitingForConcurrencyCap` | `Queued` | A concurrency cap is full. The message names the policy cap, the cluster cap or both, for example `AgentRun is held by a concurrency cap: policy cap 1 (AgentPolicy sre) reached`, and ends `; waiting for earlier queued runs` when earlier queued runs are ahead. | Nothing; it is admitted when capacity frees. To admit it sooner, cancel other runs or raise the cap. |
| `Admitted` | `Admitted` | Admitted under the AgentPolicy recorded in `status.policyName`. | Nothing. |
| `Running` | `Running` | Run identity exists; the sandbox Pod is starting or running. | Nothing. |
| `QuotaExceeded` | `Running` | A namespace ResourceQuota rejected the sandbox Pod. The run stays active and counts against the caps. The controller retries with a backoff from 5 seconds up to one minute until the Pod is created, the run is cancelled or, if it has one, the run passes its execution deadline. | Free quota in `sproozi-agents`, raise the quota, or cancel the run. The wait counts toward the run's execution duration. |
| `SandboxNotCreated` | `Admitted`, `Running` | The sandbox Pod, or something it needs first, could not be created, for a cause that may clear; the message ends with the error. Examples are a gateway host that the controller cannot resolve, an API server error or timeout, an admission webhook that does not answer, a permission the controller lacks, and a terminating `sproozi-agents` namespace. The run stays active, counts against the caps and is retried as for `QuotaExceeded`. | Fix the cause the message names, or cancel the run. If the fix changes the `AgentRuntime` or `AgentTemplate`, create a new run: this one can then fail with `RuntimeInvalid`. The wait counts toward the run's execution duration. |
| `SessionCancelled` | `Cancelled` | The cluster executor aborted this managed run and cancelled its session registration. The run ends `Cancelled` even if the controller sees the cancelled registration before `spec.cancel`, including a run cancelled while it was queued, before the executor bound it to the registration. Once a run's phase is `Cancelled` it never gets a sandbox Pod. Setting `spec.cancel` alone does not promise that: a reconcile already past its check may still create the Pod before the run ends. | Start a new run or session. |
| `SessionStopped` | `Succeeded` | A managed session's stop completed: its checkpoint and finalized usage are in the session registration. The controller waits for the sandbox to finish before ending the run. The agent's exit code is not the outcome. | Resume the session to continue. |
| `ExecutionSucceeded` | `Succeeded` | The `agent` container exited with code 0. | Review any proposed PR. |
| `TemplateNotFound`, `PolicyNotFound`, `RuntimeNotFound` | `Failed` | A referenced `AgentTemplate`, `AgentPolicy` or `AgentRuntime` is missing from the namespace. Deleting an AgentPolicy fails every non-terminal run whose template currently references it, running ones included, with `PolicyNotFound`, and stops their sandboxes. | Create the named object, or fix the reference, then create a new run. |
| `PolicyChanged` | `Failed` | The run's template was re-pointed to another policy after admission. The message is `AgentTemplate T now references AgentPolicy B, but this run was admitted under AgentPolicy A; submit a new run`. The gateway denies the run's new connections at once and closes its open ones within the [revocation bound](security-hardening.md#protect-transport-and-identities), under 16 seconds. A run admitted before `status.policyName` existed has no recorded policy, so it isn't failed: its new connections are checked against the policy the template now references. | Submit a new run, which is admitted under the policy the template now references. |
| `RuntimeInvalid` | `Failed` | The `AgentRuntime` cannot launch a sandbox; the message names the problem. It is checked when the run is admitted and just before its Pod is built, never once the run has its Pod. The [runtime rules](agentruntime.md#container-validation-rules) apply to every run; a managed run's runtime must also pass the [managed rules](agentruntime.md#managed-native-sessions), unless its session stop has completed. It is also the reason when the API server refuses the sandbox Pod, or a login claim that does not exist yet, for what it asks for: by API validation, the Pod Security level of `sproozi-agents`, a missing `RuntimeClass` or `PriorityClass`, a LimitRange, or the denial of an admission policy or webhook. The message then carries the API server's own message, for example `the API server refused the sandbox Pod: pods "sproozi-…" is forbidden: violates PodSecurity "restricted:latest": hostPort …`. It is the reason too when the runtime or template changed after a first attempt to create the Pod, because the run's [agent contract](agent-contract.md) cannot be rewritten; the message then ends `submit a new run`. | Fix the runtime, or the cluster setting that refused the Pod. Then create a new ordinary run, or start a managed session again from the session command that created it. |
| `CapabilityNotAllowed`, `EgressProfileNotAllowed`, `ResourceLimitExceeded`, `PackageScopeInvalid`, `MCPScopeInvalid` | `Failed` | The policy denied the run, template or runtime; the message names the capability, profile or limit, and what is wrong with a scope. | Request fewer capabilities, or have an administrator change the policy or runtime. |
| `GitHubScopeInvalid`, `EgressScopeInvalid` | `Failed` | The run requests a capability that could serve no request: `github.pull_request` with no entry in the policy's `githubPullRequest.repositories`, or `network.egress` with no entry in the template's `egressProfiles`. Checked only before a run is admitted: one that is already active keeps running, and the gateway refuses those requests. | Remove the capability from the run, or have an administrator fill the field the message names. |
| `InvalidRunInput` | `Failed` | The run, its template and its runtime cannot form a valid [agent contract](agent-contract.md): for example a task or instructions containing a NUL character, or an event context whose JSON encoding is over 16 KiB. The API server already rejects an empty or oversized task or instructions and a repeated capability when the object is created. The controller checks this before admission, so the run never takes a place under a cap. | Fix the template or submit a corrected run. |
| `SessionBindingRejected` | `Failed` | The run does not match the visit the cluster executor registered for it, or that registration no longer exists. | Start the work again from the session command that created it. |
| `SessionDeadlineExceeded` | `TimedOut` | The run's execution passed its deadline, including while it waited in the queue. A move doesn't extend it. An interactive session's run stays `Running` for up to 5 minutes after the deadline while its work is saved, with its agent stopped and the gateway refusing it, and then ends `SessionStopped`; this reason means the work was not saved in that time. | Resume the session, which starts a new execution with a new deadline. |
| `MaxExecutionDurationExceeded` | `TimedOut` | The run passed its execution deadline. | Narrow the task, or raise the policy's `maxExecutionDuration`. Omitting it sets no deadline from the policy. |
| `SandboxGone` | `Failed` | The sandbox Pod disappeared before the `agent` container exited, for example after eviction or deletion. | Check node and Pod events, then retry. |
| `SandboxExitNonZero` | `Failed` | The `agent` container exited with a non-zero code. | Read `status.result` and any collected sandbox logs. |
| `SandboxExitUnavailable` | `Failed` | The controller could not read the `agent` container exit code. | Check the Pod events, then retry. |
| `CancelRequested` | `Cancelled` | `spec.cancel` was set to `true`. | Nothing. |

## Immutability

After creation, these fields are immutable:

- `spec.templateRef`
- `spec.task`
- `spec.eventContext`
- `spec.capabilities`

The only mutable intent in `spec` is `cancel: true`.

## Status highlights

- `status.policyName`: the AgentPolicy the run was admitted under, recorded in
  the same status update that admits it. Active runs count against this
  policy's `maxActiveRuns`, even if their template later references another
  policy.
- `status.identity.serviceAccountName`
- `status.identity.sandboxName`
- `status.startedAt`
- `status.completedAt`

These fields record created resources and the run outcome. They contain no
credentials or raw prompt and output text.

The agent can explicitly publish a final answer tied to its Run UID. The
controller saves it as `status.result`, with `{text, truncated}`, before
deleting the Pod. This field can contain sensitive, untrusted output. It is
separate from the conditions and expires with the Run. A
missing result means unavailable; an available result can have empty text. See
[result publication](agent-contract.md#retained-final-answers).
