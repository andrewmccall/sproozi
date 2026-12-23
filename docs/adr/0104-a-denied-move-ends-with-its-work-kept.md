# 0104: A denied move ends with its work kept

Status: accepted
Date: 2026-12-23

Extends [ADR 0067](0067-a-start-ends-when-its-run-has-ended.md) and amends
[ADR 0051](0051-interactive-sessions-may-run-without-a-model-budget.md).

## Problem and constraints

A move stops the session here, then asks the cluster to prepare it. A cluster
whose template, policy or usage limits do not allow the session answers
`denied`. Home treated that like a lost reply: the session stayed `preparing`,
every `recover` was denied again, and `stop`, `resume` and `move` were refused.
Only `cancel` worked, which discards the work, unless someone changed the
cluster to suit the session.

The reply also misled. The executor said only `denied`, so home listed every
capability the session has no limit for, although the cluster might limit one.

A session must never run in two places. A denial answers one request. It says
nothing of an earlier one whose reply was lost and which may have prepared the
session there.

## Decision

**A denied start is refused, and ends as ADR 0067 ends a refused one.** Home's
protocol client reads an executor's `denied` with HTTP 403 to a `prepare` or an
`activate` as `StartRefused`. The coordinator then has the executor show that
nothing of that start can run, and only then ends it. The session is `retained`
with the checkpoint its stop saved.

**The proof is the fence, not the denial.** With no incarnation known, the
coordinator sends `abort-preparation`, which cancels any registration an earlier
attempt left and refuses every later `prepare` of that launch. With one known,
it aborts that incarnation and needs its sealed usage. If either fails, nothing
is recorded: the start stays pending, the reply says what is unproven, and
`recover` tries again.

- **Activation too.** An earlier `prepare` may have worked with its reply lost,
  after which the cluster denies the `activate`. The coordinator now ends that
  start as well. If it then finds the prepared visit already stopped, as after
  an abort whose reply was lost, it ends the start from that visit's receipt.
- **The cause does not block the fence.** One cause of a denial is that the
  executor's instructions differ from the session's. `abort-preparation` no
  longer refuses a launch for that.
- **Everything else stays pending**: no reply, a timeout, any 5xx, an unknown
  code or field, `conflict`, `expired`, `unsupported`, `invalid_request`, and
  `denied` with 401 or 426, which are about the connection.
- **Another agent's executor.** An executor denies every action, the fence
  included, for a harness it does not run. Home knows the executor's harness, so
  it refuses such a move before it stops the session.

**The executor names the capabilities it limits.** When usage limits are the
only cause, a denied `prepare` or `activate` carries `limited`: the capabilities
whose allowance is over the executor's limit or the policy's. It does not state
the limit, or which of the two set it. If any capability is not granted or any
other check fails, the denial is bare, as before.

The caller has authenticated, is approved for this executor and sent those names
itself. It could learn the same by trying one capability at a time. The other
causes, such as the policy's contents, the template or the runtime, stay
unstated.

**A move with no conversation is refused before the stop, or ends the same
way.** A cluster takes only a session with a native conversation and its
checkpoint. Before the first finished turn there is neither, and home's client
refused the launch itself, for every action, so `recover`, `cancel` and `rm`
all failed.

- An active supervisor's status now says `turnless` when a first visit has no
  conversation and no turn running. Home asks it before a move to a cluster
  and, if so, refuses without stopping anything.
- The sandbox gives that answer, it can be missing, and the agent can act on
  it. So it only avoids an interruption. If the stop then keeps no conversation,
  home's client refuses the start and the session ends stopped with what that
  stop kept.
- That end needs no fence. A launch without a thread or a checkpoint was never
  sent: every release's client validates a launch before it builds any request,
  an executor validates it again before it acts, and the coordinator never
  changes a launch it recorded. So it also ends a move that an earlier release
  left unfinished, and it doesn't contact the cluster, which may be gone.
- The reply says what the stop recorded as lost, for every move that ends
  without starting. With no conversation and no recorded loss it says only that
  the session continues from its last save: a stop by v0.3.2 or earlier lost the
  files of such a session and recorded nothing.

**Mixed versions.** The field is one of ADR 0083's later fields, so a client
that does not name it gets the bare denial it knows. From an older executor, the
new client gets a bare denial, still ends the move, and says that a usage limit
may be the cause, with the capabilities the session has no limit for. The client
refuses a `limited` that names anything the launch did not ask for.

## Alternatives and accepted tradeoffs

- **Ending on the denial alone.** Simpler, and correct for a first attempt. It
  is wrong after a lost reply, and the coordinator cannot always tell the two
  apart, since its own process may have died between them.
- **Asking the cluster before stopping the session.** A refused move would not
  interrupt the session at all. It needs a new protocol action that carries a
  launch without its checkpoint, an answer for executors without it, and a new
  coordinator step. Its answer could still change before `prepare`, so the end
  above is needed either way. Left for later.
- **Home guessing the cause from the session alone.** It named capabilities the
  cluster does not limit.
- **Sending the limit's value.** It would say what to ask for, but it is the
  administrator's setting, and the names already say where to look.
- **Moving a session's files without a conversation.** `run --cluster` starts
  from a workspace alone, but through another request. The protocol would have to
  carry a first launch with a workspace archive, and older executors refuse one.
  Left for later.
- **Ending the other 4xx answers the same way.** `unsupported` and
  `invalid_request` also repeat, but they may come from a defect or a version
  difference that an update fixes, after which `recover` completes the move.

A denied move no longer completes when the cluster is changed: the person
resumes the session and moves it again. The executor checks its own limits
before the policy's, so a second move may name another capability.

## Revisit when

- People are often interrupted by moves that are then refused, which would
  justify asking first.
- An executor serves callers who should not learn that a capability is limited.

## Implementation

- `CheckLimits` and `denialReason` in `internal/session/profile/denied.go`;
  `laterFields` in `internal/session/profile/later_fields.go`.
- `drive`, `activateDestination` and `endStart` in
  `internal/session/coordinator.go`.
- `ceilings` in `internal/runtime/kubernetes/placement/placement.go` and
  `AbortPreparation` in `abort_preparation.go` beside it.
- `NoConversation` in `internal/session/profile/protocol.go`, and `status` in
  `cmd/native-session/main.go`.
- `remoteMoveProblem` in `internal/session/home/service.go`.
- [Session commands](../reference/session-commands.md#stopping-removing-and-recovering)
  and [placement outcomes](../reference/cluster-executors.md#placement-outcomes).
