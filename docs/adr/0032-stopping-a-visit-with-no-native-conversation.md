# 0032: Stopping a visit that has no native conversation

Status: accepted
Date: 2026-10-20
Amended 2026-12-19: the limit on later failed turns is gone.
Amended 2026-12-20: such a stop keeps the files
([ADR 0101](0101-a-deadline-saves-the-work-as-it-was.md)).

## Problem and constraints

`sproozi stop` waits for a completed native turn
([ADR 0004](0004-portable-sessions-and-bounded-executions.md),
[ADR 0011](0011-native-session-compatibility-and-completion.md)). A first
visit binds its harness conversation ID only when it observes one
([ADR 0018](0018-coordinator-owns-every-visit.md)). A session that never had a
turn therefore had nothing to wait for:

- Codex writes its rollout journal only when a turn starts. A session started
  with `--detach` and never attached has no journal, so
  `harness.QuiesceNative` polled for a thread until the execution deadline.
- Claude Code whose only turn ends on a provider error never fires `Stop`, so
  the supervisor's quiesce loop waited the same way.
- Cancelling the hung stop then fenced the writer, but the Docker gateway owner
  refused to seal usage for a first visit with no bound conversation ID. The
  execution stayed in `unknown-usage` with an active visit: `recover` exited 0
  with no change, a second `cancel` reported an intent conflict, and
  `service stop` refused because the session was still active.

The completed-turn boundary must still hold for real conversations: a turn in
progress is waited for, never interrupted.

## Decision

A gated first interactive visit with no native conversation to keep is
**turnless**. The supervisor decides it, once input has been gated and quiet
for two seconds, when the launch has no selected thread and no task, and:

- Codex has no file under its `sessions` journal directory; or
- Claude Code never reported `UserPromptSubmit`, or every submitted turn ended
  with the `StopFailure` hook before any turn completed.

The decision is latched. The supervisor's status reports `turnless`;
`QuiesceNative` then skips binding and asks for quiesce, which stops the
harness process group (a controlled stop, not typed input: a turnless Codex may
be showing a startup prompt) and replies `stopped` with `turnless` and no
thread. Only that reply may end quiesce without a thread.

The Docker placement records the visit as turnless, revokes and fences it,
seals its usage and saves its files, without a conversation, as the session's
workspace. Until 2026-12-20 it captured nothing, so files that a person or a
tool had changed were lost without a word. The coordinator accepts a stop with no
checkpoint only when the execution has never kept one and the stop names no
thread. The visit is retained with its receipt and no checkpoint, and the
execution goes idle with that workspace. A later visit of
the same execution from that workspace has no thread, like the first one; the
first stop that finds a conversation binds it. Journal validation allows such
workspace visits only before the first kept checkpoint.
[ADR 0034](0034-resume-continues-every-home-session.md) makes `resume` the way
to continue a stopped session: for a turnless one it starts a new execution
from the saved workspace.

The Docker gateway owner now seals a first visit whose conversation ID was
never bound. The receipt then refuses any later binding. This also lets a
cancellation of such a visit finish instead of staying in `unknown-usage`.

`recover` no longer reports success while a cancellation stays unresolved: it
returns an error naming what it waits for (usage not finalized, or the stop not
yet proved). A `cancel` with a new operation on an execution that already has
one tells the user to run `recover`.

## Alternatives

- **Time out the wait and force-stop.** A deadline shorter than the
  execution's would bound the hang but would also interrupt real long turns,
  breaking the completed-turn boundary.
- **Keep the workspace the visit started from.** This was the choice until
  2026-12-20, because saving files alone needed a helper command and a way to
  restore them. It took the workspace of a visit without a completed turn for
  unchanged, but a person can change files with `docker exec`, a startup hook
  or the agent's own shell command can, and so can a tool in a turn that failed.
  ADR 0101 added the command for a deadline and for quitting the agent.
- **Treat a missing journal as "unknown" and make users cancel.** With the seal
  fix cancellation now works, but `stop` would still hang for the most common
  first-use case.
- **Detect any idle harness from gateway traffic.** Tools can run without model
  calls, so silence at the gateway does not prove a turn ended.

## Consequences and limits

- A prompt typed but not submitted before the stop is discarded, as before.
- Files that can't be saved, because they exceed the limit or there is no room,
  leave the workspace the visit started from, and the stop says that the work is
  lost. It does not wait for a higher limit, as a stop with a conversation does.
- A conversation whose later turn failed or was interrupted after an earlier
  one completed is not turnless. Until 2026-12-19 a stop did not accept such a
  turn, nor a Codex first turn that ended that way, so `stop` waited and
  `cancel`, which discards the session, was the way out. The clients record how
  each turn ended, so a stop now keeps the conversation
  ([ADR 0035](0035-bounded-graceful-stops-and-settled-input.md#amendment-an-ended-claude-code-or-copilot-turn-is-a-stop-boundary-2026-12-19)).
  A Claude Code visit with a failed turn and a prompt queued behind it is not
  turnless either, since that prompt's turn runs next.
- A stopped turnless session resumes from its saved workspace. A move to
  Kubernetes, which needs a checkpoint, is refused for an execution with no
  kept conversation. A move to Kubernetes requested while a
  turnless first visit is still running stops it, then cannot prepare the
  destination; `cancel` ends that execution, and a new `start` begins again
  from the same directory, without the files the visit changed.
- [ADR 0035](0035-bounded-graceful-stops-and-settled-input.md) bounds each wait
  for a turn and keeps terminal input that submits nothing from blocking it.
- A Kubernetes visit can be turnless too since
  [ADR 0057](0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md),
  and keeps the same.

Revisit if a harness gains a supported lifecycle signal for failed turns.

Implementation: [native supervisor](../../cmd/native-session/main.go),
[Claude lifecycle](../../cmd/native-session/claude.go),
[shared handoff](../../internal/harness/native_control.go),
[Docker placement](../../internal/runtime/docker/placement.go),
[Docker gateway owner](../../internal/gateway/docker/owner.go),
[coordinator](../../internal/session/coordinator.go) and
[journal rules](../../internal/session/rules.go).
