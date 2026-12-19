# 0100: An expired cluster session is saved before its sandbox goes

Status: accepted
Date: 2026-12-19

Amends [ADR 0056](0056-whoever-starts-work-sets-its-deadline.md) and
[ADR 0060](0060-no-state-waits-on-a-deadline-to-end.md) for interactive
sessions on Kubernetes.

## Problem and constraints

A session that reaches its deadline is meant to end `retained`, with its work
saved. On Kubernetes three parts acted on the deadline at the same instant. The
supervisor stopped the agent, the checkpoint helper ended, and the controller
timed the run out and deleted its Pod. The executor notices an ended agent
within 15 seconds and captures through the helper, so it always came too late.
The work was lost, the executor could no longer find the sandbox, and the
session stayed `active` for ever.

A hostile sandbox must not gain time by stalling, and nothing in it may reach a
provider after the deadline.

## Decision

**The deadline ends the agent. The sandbox may outlive it, only to be saved.**

- The supervisor stops the agent at the deadline, and the gateway refuses the
  expired registration from then on, as before.
- The controller leaves the run `Running` and its Pod in place for at most
  `session.SaveGrace`, 5 minutes, while the executor stops the visit. It ends
  the run at once when the stop completes.
- The checkpoint helper's own deadline is the session's plus the same constant.
  It holds no credential and runs no workload.

**The hold is bounded by the trusted side.** Its clock is the deadline in the
session's registration, which only the executor's service account and cluster
administrators can write. A controller restart or a retried stop does not move
it. What the sandbox does can only shorten it: the run times out at once when
its agent container is not seen to end within `registry.AgentStopGrace`, 30
seconds after the deadline, when the Pod is being deleted, or when the helper
has ended. A container status a kubelet made up is not an end. A cancel still
ends the run immediately.

During the hold the run counts against its concurrency caps and its Pod against
quota. Both are released at the bound at the latest.

**An unsaved session ends honestly.** A visit whose helper ended before
anything was captured finishes its stop. It keeps what it started from, so
`resume` continues from the last checkpoint, and it is `failed`, with a message
that the work since then is lost. The Pod's writer fence still proves the agent
ended, even after the controller released the run. A Pod that is gone without
that proof leaves the session `unknown-stop`, never `active`
([ADR 0010](0010-managed-session-authority-and-admission.md)).

**The executor has time to save.** Its exit sweep bounds only its check at 30
seconds; the stop it starts has an ordinary stop's bound. Sessions are settled
at the same time, so one slow stop does not use up another's 5 minutes. A stop
that fails after the deadline, whoever began it, is repeated by every sweep until
the bound, also by a restarted executor, and once more after it to end honestly.

Tasks and unmanaged runs are unchanged: their deadline ends the run at once.

## Alternatives

- **Stop early, so saving ends by the deadline.** It takes time from the person,
  can meet a running turn, and needs the executor awake at that moment.
- **Let the controller capture the work.** It would need to execute in sandbox
  Pods and store conversations, which it has no permission or place to do.
- **Hold until the stop completes.** An executor that is down would keep an
  expired sandbox for ever.
- **Let the sandbox ask for more time.** The sandbox is not trusted to set its
  own bound.

## Consequences and limits

- An executor, or the home machine of a session moved to a cluster, that is down
  for the whole 5 minutes loses the work since the last checkpoint.
- A Pod built by an earlier controller has a helper that ends at the deadline.
  The controller sees that, and the session ends `failed` as above.
- An evicted or deleted Pod still loses its unsaved work, since both containers
  are told to stop together. The session now ends with the same message.

Revisit if captures approach 5 minutes, or if checkpoints are taken while a
session runs.

Evidence: `TestControllerLeavesAnExpiredSessionsPodUntilItsWorkIsSaved` runs the
real controller, placement and coordinator past a deadline.
`TestExpiredSessionKeepsItsSandboxOnlyWhileItCanBeSaved` covers the bounds,
`TestExpiredManagedRunIsRefusedWhileItsWorkIsSaved` the gateway and
`TestASessionWhoseSandboxEndedUnsavedEndsFailedAndResumable` the honest end.

Implementation: [controller](../../internal/controller/session.go),
[bound](../../internal/session/kept.go),
[placement](../../internal/runtime/kubernetes/placement/lifecycle.go) and
[exit sweep](../../internal/work/interactive.go).
References: [session commands](../reference/session-commands.md),
[AgentRun](../reference/agentrun.md).
