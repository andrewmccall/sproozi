---
name: verify-stop-protocol
description: Check a change to Sproozi's managed-session stop (native supervisor quiesce, conclude and exit; Kubernetes placement Stop and lost-reply handling; coordinator stop phases; the remote executor's turn_pending answer) against the TLA+ stop-protocol model with `make verify-formal`. Use when a change touches a covered file below, or when a stop ends in unknown-stop, loses a turn or hangs.
---

# Verify the managed-session stop protocol

The model is [`StopProtocol.tla`](../../../hack/verify/formal/stop-protocol/StopProtocol.tla).
It covers one stop of one managed visit on a Kubernetes placement, from the
coordinator's `Stop` to the recorded outcome. The promise it checks:

> A stop ends in exactly one recorded outcome: retained, with the conversation
> kept, or exited, a named failure. unknown-stop is recorded only after the
> placement got no reply or an error. A stop still waiting for its turn stays
> `stopping`. A stop the supervisor acknowledged is never unknown-stop and never
> loses its turn, unless the network lost the reply.

The harm when it breaks: the session lands in unknown-stop or loses a completed
turn although the agent stopped. Unit tests never caught this class of bug;
live Kind runs did (see `3d1241eb`).

## Does the change touch the model?

Coverage, confirmed against the code at the sync commit
**`fa1fc8ab`**:

| Code | Model action or definition |
| --- | --- |
| `cmd/native-session/lifecycle.go`: `transitions`, `forcedFrom`, `lifecycle.apply` (evGate, evFinish, evFinished, evExited, forced events) | `sup` and `cause` in every supervisor action |
| `cmd/native-session/main.go`: `handle` (quiesce case, `quiesceReplyGrace` wait, `conclude`) | `QReply`, `QGrace`, `QConclude` |
| `main.go`: `quiesce` (gateInput, the observe loop, `n.Done`, the `quiesceWait` bound, `finishing`, the overtaken reply) | `QAccept`, `QObserve`, `QBound`, `QFinishing`, `QSettle` |
| `nativeAdapter.observe` (`codex.go` `observeCodexTurn`, `claude.go` `observeClaudeTurn`, `copilot.go` `observeCopilotTurn`) and what ends a turn (`internal/harness/codex_state.go` `EndedCodexTurn`) | `StopBoundary`, `EndedTurnStops`, `HarnessCompletesTurn`, `HarnessEndsTurn` |
| `main.go`: `finishTurn`, `nativeAdapter.finish` / `quits` | `QFinish`, `Quits` |
| `main.go`: `endGracefully`, `exitCause.forced` | `QSettle` |
| `main.go`: `watch`, `stop`, `conclude`, `serve` (the `s.done` exit) | `Watch`, `ForceBegin`/`ForceKill`/`ForceSettle`, `SupervisorExits` |
| `cmd/native-session/deadline.go`: `expire`, `watchDeadline` | `ForceBegin` |
| `internal/harness/native_control.go`: `QuiesceNative` (`ErrQuiesceUnacknowledged`, `NativeTurnPending`) | `PlReceive` |
| `internal/harness/registry.go`: `ProvesCompletion` | `ProvesCompletion` |
| `internal/runtime/kubernetes/placement/lifecycle.go`: `Stop`, `quietSource`, `ended`, `endsWithin`/`lostReplyWait` | `PlStop`, `PlReceive`, `PlLostEnded`, `PlLostTimeout`, `PlFence`, `EndedResult` |
| `internal/session/profile/server.go`: `handler.fail` (turn_pending) | `Refused` |
| `internal/session/coordinator.go`: `stopSource`; `internal/session/phase.go`: evTurnPending, evStopUnproven, evStopped | `Refused`, `PlFence`, `coord` |

Run `git diff fa1fc8ab -- <the files above>`. If it
is empty, the model still describes the code: run the check. If not, read each
hunk against the row it falls in and decide whether the model's action still says
what the code does, step for step.

## Run it

```sh
make verify-formal
```

It downloads `tla2tools.jar` v1.7.4 into `bin/`, checking its pinned SHA-256
(`hack/verify/install-tla2tools.sh`), and runs `hack/verify/formal/run.sh`,
which needs Java 11 or later. It takes a few seconds. Every configuration in
`hack/verify/formal/stop-protocol/` has an expected result in `run.sh`, and the
script fails when any result differs:

| Configuration | Expected | What it is |
| --- | --- | --- |
| `current` | pass | Current main with a forced stop (deadline or SIGTERM), one lost reply and a self-exit allowed. Safety, liveness (`StopEnds`) and `OutcomeRecordedOnce` |
| `current-acked` | pass | Current main without a forced stop, adding `AckedStopIsKept` |
| `finding-forced-conclude` | fails `AckedStopIsKept` | Open finding, below |
| `finding-ended-turn` | fails `StopEnds` | Open finding, below |
| `pre-fa1fc8ab` | fails `StopEnds` | `EndedTurnStops = {}`: no stop accepted a Codex turn that ended on an error or an interruption, so every repeated stop waited out its bound for ever |
| `pre-3d1241eb` | fails `AckedStopIsKept` | `ReplyGrace = FALSE`: a stopped quiesce concluded at once, so PID 1 exited before the exec stream delivered the reply |
| `pre-ea67ac41` | fails `UnknownStopOnlyWhenUnproven` | `TurnPendingCode = FALSE`: the executor answered a turn still pending as unavailable |
| `pre-1d924314` | fails `KilledTurnAcknowledged` | `Overtaken = "all"` (3a0eb0d5): a Claude Code or Copilot completed turn was not acknowledged when a forced kill landed first |
| `pre-3a0eb0d5` | fails `OvertakenQuitNotAcknowledged` | `Overtaken = "ignored"`: an overtaken Codex stop replied stopped beside a forced exit report |

A failing variant prints its trace as action names. Read every TLC result,
pass or fail, with the `/statechart` skill: it tells a violation as its
shortest path in plain words and draws the state chart of a pass.

## Open findings

`finding-forced-conclude`: Claude Code or Copilot; the stop's kill ends the harness; the
deadline (or SIGTERM) then runs `stop(e)`, and phase finishing becomes forcing.
The exit watcher settles forcing to ended and concludes, so `s.done` closes.
`quiesce`'s `endGracefully` then decides a `stopped` reply (1d924314), but
`serve` has already returned and PID 1 exits. The reply is cut,
`ErrQuiesceUnacknowledged` gives unknown-stop, and the retry's `ended` records
an exit, losing the turn. `stop(e)`, and the watcher's conclude for a forcing
phase, never wait for an acknowledged reply in flight. When the code is fixed,
this configuration passes and `run.sh` fails. Then add `AckedStopIsKept` to
`current.cfg`, delete `finding-forced-conclude.cfg` and its row in `run.sh`, and
update this section.

`finding-ended-turn`: Claude Code or Copilot completes a turn, and a later one
fails on a provider error or is interrupted. The visit is not turnless, so the
stop waits for a completed turn while input is gated, and none can come: each
repeated stop waits out its bound again, and only `cancel` ends the session.
Codex had the same trap until fa1fc8ab. `current` allows ended turns for Codex
alone (`EndedTurns`). When a stop accepts them for another harness, add it to
`EndedTurnStops` and `EndedTurns` in every configuration; once both are in,
delete `finding-ended-turn.cfg` and its row in `run.sh`.

## Real bug or modelling error?

Take the trace and replay it against the real code before you call it a bug:

1. Map each step to its row in the coverage table and check that the code
   allows that order. One action is one step in the code: a step under
   `s.mu`, one goroutine's wait, or one placement call. A trace that needs two
   code steps to happen at once, or a step the code cannot take from that
   state, is a modelling error. Fix the model.
2. Reproduce it in Go with the existing seams in `cmd/native-session`.
   `overtaken`, `slowlyWatched` and `withAdapter` in `overtaken_test.go`, and
   `net.Pipe` with `handle` in `quiesce_reply_test.go`, reach every
   supervisor step. A trace that reproduces is a bug: report it with the trace
   in the code's words. Change neither the property nor the model to make it
   pass.
3. Deadlocks and liveness lassos are usually model errors: a variable shared
   between two connections, or fairness on a disjunction that lets a retry loop
   starve `SupervisorExits` (each action has its own `WF_vars`).

## When the code changes on purpose

Change the action that the coverage table names so it states what the new
code does. Keep each variant failing: a variant that starts to pass means the
model lost the step that caught that bug. Add a variant for any new bug you
fix in covered code, named `pre-<fixing commit>.cfg`, with a row in `run.sh`.
Move the sync commit above forward only after you have read every covered
hunk since it and confirmed that the model describes the code at the new commit.

## Bounds and what is not covered

One visit and one stop. Three harness kinds: Codex quits and proves
completion; Copilot is killed and proves it; Claude Code is killed and never
proves it. At most one forced stop and at most one network
loss, and only of a reply already written. The grace period (10 s) is assumed
to outlast delivery on a live stream. Not modelled: the Docker placement and
its lost-reply retry (bf4e682f), turnless first visits and thread binding
(64c3ba29, `isTurnless`, `observeNativeThread`), the three seconds a stop waits
for a prompt queued behind an ended turn (`inputSettle`), `finishTurn`'s quit timeout,
the forced kill after `quitWait` and `evFail`, checkpoint capture and
`finishReplyGrace`, usage sealing (unknown-usage), fencing failures, cancel and
abandon, revocation, and the exit cause decided in `internal/nativepty`
(cb512e43). A pass covers the model under these bounds, not the code: the
end-to-end evidence stays `make verify-claude-remote-kind`.
