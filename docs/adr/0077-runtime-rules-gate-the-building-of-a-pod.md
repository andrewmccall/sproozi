# 0077: Runtime rules gate the building of a Pod

Status: accepted
Date: 2026-11-25

Corrected 2026-12-05: the runtime rules do not cover everything the API
server refuses in a Pod. A runtime with, for example, a `hostPort` or an
`Unconfined` seccomp profile (refused by the `restricted` Pod Security level
of `sproozi-agents`) or a negative `ephemeralWorkspace.sizeLimit` (refused by
API validation) passed `ValidateRuntime`, and its run stayed `Running` without
end, counted against its caps, while every Pod create failed and was retried.
`Ensure` and `EnsureManaged` now report an `Invalid` response, or a
`Forbidden` one from Pod Security, as `ErrInvalidRuntime`, so the run fails
with `RuntimeInvalid` and the API server's message when its Pod is created. A
quota rejection, an authorization failure and a server error are still
retried. Such a run holds its place under its caps from admission until that
create, normally a few reconciles.

Corrected 2026-12-19: matching `Invalid` and the Pod Security text missed every
other refusal. A missing `RuntimeClass`, a LimitRange or a webhook's denial
was retried without end while the run showed `Running` and `Ready`, as was a
gateway host that does not resolve. The controller now sorts each failure to
create the Pod, or the login claim it mounts, by the API server's status:

- `Invalid`, `BadRequest` (a webhook that denies without a code) and an
  admission plugin's or webhook's `Forbidden` refuse what the object asks for,
  and fail the run with `RuntimeInvalid`.
- Everything else may clear and is retried with the backoff of a quota
  rejection, with `Ready` `False`, reason `SandboxNotCreated` and the error.

`Forbidden` also answers the controller's own missing permission. Authorization
runs before the request body is read, so its status names the resource but no
object, and that is how the two are told apart. Four admission denials that
clear by themselves carry the same status as a lasting one and are recognised
by text: a used-up quota, a quota not yet counted, a plugin still starting and
an unreadable ServiceAccount. A terminating namespace has its own status cause.
A failure whose class is unclear is retried, because a visible wait costs less
than ending a run that could have started. Failing only after some number of
refusals was rejected: it needs a stored count and delays every real refusal.

A refused login claim is sorted this way only if the login has no claim yet.
Admission refuses the create of a claim that exists too, so the controller then
reads it and uses it
([ADR 0092](0092-the-controller-reaches-sandbox-objects-only-in-sproozi-agents.md)).

Partly supersedes [ADR 0027](0027-configurable-concurrent-admission.md): its
rule that "a later edit that breaks the runtime of an active run fails that
run". The rest of ADR 0027 stands, including that a policy tightening fails
active runs.

## Problem and constraints

ADR 0027 checks an `AgentRuntime` (`SandboxClient.ValidateRuntime`: the
template rules, the trust bundle and, for a managed run, the managed rules) in
`resolveAdmission`, which every reconcile of a `Queued`, `Admitted` or
`Running` run goes through. It chose this so that a runtime that cannot launch
fails a run before it takes a place under a cap, and reused the per-run
re-evaluation that already applies a policy change. A consequence it recorded
as intended was that an edit breaking the runtime of an active run fails that
run, as a policy tightening does.

That consequence has a cost the record did not weigh. One bad edit to a
runtime fails every live run and session on it at once: the controller marks
each `Failed` with `RuntimeInvalid` and deletes its Pod, and each managed
session loses the work since its last checkpoint. On the remote executor the
same check made `Activate` deny such a session and cut an attached terminal
within about a second. Yet the edit itself changes nothing in a running
sandbox: a Pod's containers, volumes and security settings are immutable once
created, and the trust bundle is an immutable ConfigMap the Pod already
mounted. The runtime rules protect what a new Pod is built from, and an
existing Pod was built from a runtime that passed them.

The controller builds a run's Pod once. A run has a Pod once
`status.identity.sandboxName` is recorded; it never builds a second, and a Pod
that disappears ends the run with `SandboxGone`.

## Decision

Runtime rules gate the building of a Pod. They are checked when a run is
admitted, so a run on a broken runtime never takes a place under a cap, and
again when its Pod is about to be built. A run or session that already has
its Pod is not failed with `RuntimeInvalid` when its `AgentRuntime` is edited
into an invalid state, and is not failed for it when the edit is reverted;
anything that needs a new Pod on the broken runtime fails with
`RuntimeInvalid`. An edit that also breaks the policy's resource bounds (a
limit removed or raised, a container added) still fails the run with
`ResourceLimitExceeded`, because the policy is evaluated on every reconcile,
and the executor's `Activate` and `Attach` deny it. Deleting the `AgentRuntime`
still ends its runs with `RuntimeNotFound`.

- **Controller.** `resolveAdmission` calls `ValidateRuntime` only for a
  `Queued` run. `ensureSandbox`, which runs only while no sandbox is recorded,
  calls it again, then creates the agent contract and builds the Pod. Any
  error wrapping `ErrInvalidRuntime` from these steps (from `ValidateRuntime`,
  the contract's harness rule, `BuildManagedPodSpec`'s managed rules or the
  gateway address) fails the run with `RuntimeInvalid`. One reconcile reads the
  runtime once and uses that copy for the check and the build, so no edit can
  land between them; the mapping is defensive, keeping any `ErrInvalidRuntime`
  from the build path terminal rather than retried.
  The agent contract is no longer re-ensured once the Pod exists: it is
  immutable, built from the runtime, and the Pod already mounts it.
- **All of `ValidateRuntime`.** The ordinary template rules, the trust-bundle
  check and the managed rules (ADR 0027's 2026-11-25 correction) all follow
  this rule. The trust bundle is no different: the running Pod already holds
  the bundle it was built with, and a changed or missing ConfigMap matters only
  to the next Pod.
- **A completed session stop** builds no Pod, so it is not checked; it ends
  `Succeeded` with `SessionStopped` on any runtime.
- **Remote executor.** `Prepare` of a launch whose locally recorded
  registration reference is empty (a registration created but not yet recorded,
  after a crash between the two, counts as empty) refuses
  a broken runtime with the start refusal of ADR 0067, after every check that
  answers `denied`. A repeated `Prepare` of a registered launch, `Activate`
  and `Attach` do not apply the runtime rules; they still check the template,
  its instructions, the policy, the allowances and the deadline cap.

## Alternatives

- **Keep failing active runs (ADR 0027).** It stops work on a runtime the
  administrator now considers wrong at once, with no further action. Rejected:
  a mistaken edit costs every live session its unsaved work, and the edit does
  not make any running Pod less safe.
- **Fail them, but drive a graceful stop with a checkpoint first.** It would
  keep each session's work while still ending it. The owner considered this
  and did not choose it: it ends sessions nobody asked to end, adds a
  controller-driven stop path beside the owner's and the executor's, and still
  turns a reversible edit into an outage.
- **Refuse the bad edit at apply with an admission webhook.** Decided against
  separately (ADR 0027 records why: serving certificates, webhook
  infrastructure, and no view of later trust-bundle changes). The owner chose
  instead a status condition on the `AgentRuntime` that reports whether it can
  launch; that is planned, not built.
- **Keep the every-reconcile check, skipped when a sandbox is recorded.** It
  would give the same outcomes with a second conditional path through
  `resolveAdmission`. Rejected for checking where the Pod is built, which is
  the one place the rule protects and also catches an edit that lands after
  admission.

## Tradeoffs and consequences

- A running session can outlive the validity of its runtime. Its Pod was built
  from a runtime that passed every rule, but the runtime it names may no longer
  pass them.
- An administrator who needs sessions off a runtime must stop them. Ask each
  session's owner to `stop` it, which keeps a checkpoint, or set
  `spec.cancel: true` on the AgentRun, which ends it without one. Deleting the
  `AgentRuntime` fails every active run on it with `RuntimeNotFound`.
- Until the status condition exists, a runtime that is invalid is discovered
  only by the next run admitted or started on it, which fails with
  `RuntimeInvalid`.
- Other per-reconcile checks still read the runtime: the policy evaluation
  (for example a resource limit raised above the policy's bound, or an edit
  that breaks a runtime rule and also removes the agent container's CPU limit
  or adds a third container so the combined limit exceeds the bound, fails an
  active run with `ResourceLimitExceeded`) and the agent-contract input check
  (`InvalidRunInput`). They are policy and input checks, not runtime rules, and
  apply to a stopped session too.
- A run with no Pod yet whose runtime or template gets a valid edit that changes
  the agent contract (for example another model or gateway endpoint) after the
  contract was written fails with `RuntimeInvalid`, and the message says to
  submit a new run (since 2026-12-19; before, it was retried until its
  deadline). The contract is immutable, so only undoing the edit could have
  helped. It is not replaced, because a Pod whose creation was not recorded may
  already mount it.
- If the controller loses the status write that records a just-created Pod and
  the runtime is edited before the next reconcile, that reconcile checks the
  runtime again and fails the run although its Pod exists.

## Revisit when

- The `AgentRuntime` status condition exists: an administrator might then want
  an opt-in to stop sessions on a runtime that reports it cannot launch.
- The controller gains a path that rebuilds a Pod for an active run, which
  would then have to pass the runtime rules.
- A runtime rule protects something a running Pod reads after it starts, so
  that an edit changes a running sandbox.

## Links

- [AgentRuntime reference](../reference/agentruntime.md#runtime-class)
- [AgentRun reasons](../reference/agentrun.md)
- [Remote executor placement outcomes](../reference/cluster-executors.md#placement-outcomes)
- [ADR 0027](0027-configurable-concurrent-admission.md),
  [ADR 0067](0067-a-start-ends-when-its-run-has-ended.md)
- Implementation: `internal/controller/reconciler.go` (`resolveAdmission`,
  `failInvalidRuntime`), `internal/controller/execution.go` (`ensureSandbox`),
  `internal/runtime/kubernetes/placement/placement.go` (`prepareProfile`,
  `liveProfileInput`)
