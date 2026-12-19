# 0035: Bounded graceful stops and settled terminal input

Status: accepted
Date: 2026-10-20

Extended: [ADR 0038](0038-exited-agents-and-one-recovery-path.md) makes a
repeated stop continue the pending one and names `sproozi stop ID` in every
message for a stuck stop. [ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md#amendment-a-stop-outlives-its-request-2026-11-16)
(2026-11-16) sizes remote request timeouts from these bounds and has a remote
executor finish a stop whose request ended.
Amended [below](#amendment-an-ended-codex-turn-is-a-stop-boundary-2026-12-19)
and [again for the other harnesses](#amendment-an-ended-claude-code-or-copilot-turn-is-a-stop-boundary-2026-12-19)
(2026-12-19): a stop no longer needs the last turn to have completed.
[ADR 0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md)
(2026-12-19) replaces the rule that an unknown record blocks the stop, and
reads Claude Code's status record by its process ID.

## Problem and constraints

`stop` and `move` wait for a completed native turn
([ADR 0004](0004-portable-sessions-and-bounded-executions.md),
[ADR 0011](0011-native-session-compatibility-and-completion.md)). Testers saw
Claude Code stops wait for many minutes after a turn that had finished, with no
output, until they cancelled. Two causes were found live:

- Claude Code 2.1.302 writes `api-request-blob` request caches with role
  `system` from a conversation's second model request. The transcript
  validator accepted only `user` and `assistant`, so it rejected every such
  transcript, and the supervisor could never see a completed turn.
- The completion barrier counted every accepted terminal write as new input
  after the last `Stop` hook. A real terminal writes without the user typing a
  prompt: focus reports when the window loses focus, and replies to the
  queries Claude Code prints, including those replayed on attach. Any of
  these blocked the stop until the execution deadline.

The barrier exists because a prompt queued during a turn is submitted after
that turn's `Stop`, so an earlier completion must not be reused while such a
prompt could follow.

## Decision

- Accept role `system` in Claude request caches. They stay outside the
  primary chain and change neither its leaf nor launch configuration.
- Keep the input barrier but let it settle: once input is gated, if neither a
  terminal write nor a lifecycle hook has arrived for three seconds, input
  accepted after the completed turn no longer blocks it. A prompt that input
  submitted, or one queued during the turn, reports `UserPromptSubmit` within
  that time and clears the completion as before.
- Bound each graceful wait to two minutes: the wait for a first visit's
  conversation ID and the supervisor's quiesce. When it passes, the supervisor
  leaves the harness running with input gated and reports what it waits for,
  in fixed words. The stop fails with `ErrNativeTurnPending`, the execution
  stays `stopping`, and the message says to repeat the command or run
  `sproozi cancel ID`. Repeating it waits again from the same state.
- The CLI prints, after 30 seconds of `stop` or `move`, that it waits for the
  current turn and how to force-stop instead.

## Alternatives

- **Count only writes that contain Enter.** It ignores focus reports and query
  replies but still blocks after Enter on an empty prompt, which submits
  nothing and reports no hook.
- **Drop the barrier.** A prompt queued during the turn could then be lost by
  a stop that accepted the earlier completion.
- **Force-stop when the bound passes.** That would interrupt long genuine
  turns, which ADR 0004 waits for; the user chooses with `cancel`.
- **Show live progress from the placement.** The placement holds its operation
  lock while it waits, so status cannot ask the supervisor without new
  concurrency; a bounded reply gives the same information.

## Consequences and limits

- A prompt whose hook arrives more than three seconds after the last input or
  hook could be lost by a stop. Claude Code reports it synchronously before
  its model call.
- A turn longer than two minutes needs the stop repeated. The session keeps
  running with input paused meanwhile, and `attach` refuses it until the stop
  finishes or is cancelled.
- The request-cache rule follows Claude Code 2.1.302 and needs review with
  each client update; an unknown record still blocks the stop, now with a
  bounded, explained wait.

Revisit if Claude Code offers a lifecycle signal for queued prompts, or if
users need status to show what a running stop waits for.

## Correction: the wait after the quit (2026-11-15)

The two-minute bound covered only the wait for a completed turn. The wait
that followed, for the harness to exit once asked to quit, ended only at the
execution deadline. Since [ADR 0056](0056-whoever-starts-work-sets-its-deadline.md)
a session may have none, so a harness that ignored its quit, because of a
modal prompt, a hang or a client whose quit changed, held the supervisor's
action lock for ever. The stop never returned, the control client gave up
after five minutes, and every repeated stop waited behind the first.

That wait now ends at the earlier of the deadline and 30 seconds. Codex
exits within seconds of its quit; the bound, with the two-minute turn wait
and a three-second kill, fits inside the five minutes the control client
waits for the reply. A Codex still running then is killed and waited for at
most three more seconds, within the deadline. The turn was observed complete
and input was gated, so no work is in flight, and the supervisor observes the
same completed turn again before it accepts the stop. The reply is then
`stopped` with the conversation and turn, its exit reason is `forced-stop`,
and no exit report is written: the stop is neither a deadline nor the
harness's own exit ([ADR 0038](0038-exited-agents-and-one-recovery-path.md)).
The supervisor exits 0, as after any graceful stop, so a placement that lost
the reply and reads only the exit code does not take it for a failed agent.
The placement still fences the container itself and validates the captured
state. The stop counts as forced only when the supervisor's kill ended the
harness; one that exited by itself as the bound passed keeps its own code
and reason, so a crash is not hidden. A turn that changed, or a kill not
confirmed, fails the stop with the cause `failed`.

A Codex whose terminal input buffer is full cannot take the quit at all: it
is not reading its terminal, which is the hang the bound exists for, and
waiting longer would not change that. With the turn complete and input gated
the same argument holds, so it is killed at once, as at the bound.

Claude Code and Copilot are always stopped by a kill after completion, so
for them the bound limits only the wait for that kill to be confirmed. One
confirmed within three more seconds stops them as usual, and the supervisor
logs that the confirmation was late, not that a quit was ignored; one not
confirmed by then fails the stop. A deadline earlier than the bound, or
inside the three seconds, ends the stop as the deadline. The turnless stop's
wait has the same 30-second bound.

This applies the principle that no state depends on a deadline to end.

## Amendment: an ended Codex turn is a stop boundary (2026-12-19)

A stop waited for a *completed* turn. A Codex turn that ended on a provider
error, a rejected key or a spent budget, or that the user interrupted with
Esc, never completes, and the stop itself pauses the input that could start
another. Every stop waited two minutes and failed, `attach` was refused, and
the one exit was `cancel`, which discards the session with every turn
completed before. A `!` shell command run before any prompt was trapped the
same way: its journal has no approved instructions, because Codex writes
those at its first model turn.

Codex's journal does record the end. The pinned 0.178.0 writes `task_complete`
with an `error` when a turn fails and `turn_aborted`, naming the turn, when
the user interrupts it. A turn still running has only its `task_started`. The
pinned client also resumes each such journal in a new home, with the earlier
turns, the failed prompt and settled tool calls in the next request. So for
Codex:

- A stop, and the checkpoint after it, accepts a final turn the journal
  records as ended, completed or not. The journal decides, never elapsed
  time: a turn with no end row, an abort that does not name it, a row cut
  short or an unknown event is a running turn, and the stop waits. A tool call
  with no result is still refused.
- A journal of `!` commands alone needs no approved instructions, since it
  made no model call. The launch that resumes it supplies them. Once a model
  call was made they are required as before.
- A gated stop accepts an ended turn only after the journal, and any terminal
  input, has been quiet for the same three seconds. Codex starts a prompt
  queued during a turn just after that turn ends, up to 185 ms after it on the
  pinned client, and records no queue. This also closes that gap after a
  completed turn. A session already idle for three seconds stops at once.
- A task's stop is its completion, so a task still needs its own turn to have
  completed. One whose turn failed is not reported as finished.
- The final answer of such a conversation is the last one a completed turn
  gave.

Considered and rejected: failing the stop promptly and reopening input. It
leaves a session that cannot stop until a turn completes, which a spent budget
or a rejected key prevents. `stop` and then `resume`, with its new allowance,
is now the way out of both.

Claude Code and Copilot had the same trap after a completed turn; the next
amendment covers them.

An older executor, checkpoint helper or runtime image refuses a checkpoint
whose last Codex turn did not complete, and an older supervisor still waits as
before. Update them together.

Revisit if Codex records queued prompts or changes how it ends a turn;
`TestStockCodexStopsAndResumesAfterATurnThatDidNotComplete` runs the installed
client through it.

## Amendment: an ended Claude Code or Copilot turn is a stop boundary (2026-12-19)

The pinned Claude Code 2.1.348 and Copilot 1.0.127 were run against a loopback
provider through each way a turn can end. Both resumed every resulting
conversation in a new home, with the earlier turns in the next request. What
they record differs:

| The last turn | Claude Code | Copilot |
| --- | --- | --- |
| Refused: provider error, rejected key, spent budget, cut response | After its last retry, a `StopFailure` hook and an `isApiErrorMessage` row | After its last retry, `assistant.turn_end`, then `session.error` |
| Interrupted while text streams | No hook; the partial reply and an interruption row | `assistant.turn_end`, then `abort` |
| Interrupted while a tool runs | No hook; a rejected result for each call and an interruption row | `assistant.turn_end`, then `abort`; the call gets no end |
| Interrupted before any output, or during a retry | No hook and no row | `abort` or nothing, and the prompt is taken back out of the journal |
| Running, or retrying | No hook and no row | No row |

So Claude Code's transcript cannot tell the last two apart. Its status record
can: `sessions/<pid>.json` in its home is `busy` from a prompt to the end of its
turn, through tools, retries and queued prompts, and `idle` otherwise. It is
Claude Code's own record of the turn, not elapsed time. Therefore:

- Copilot's journal decides, as Codex's does. A `session.error` or `abort` after
  the turn's end is a boundary, an `abort` ends the turn's tools, and the
  journal and terminal input must have been quiet for three seconds.
- A Claude Code turn the hooks saw complete is a boundary as before, unless the
  status record shows another running: a queued prompt starts with no hook.
- Without that completion, Claude Code's turn ended when the status record has
  been `idle` for two seconds, since after the last prompt. The record changes
  up to 0.1 s before the turn's last rows are written, hence the wait. Every
  tool call in the transcript must have a result. A record that is missing, half
  written or ambiguous ends nothing, and the stop waits as before.
- A task still needs its own turn to have completed.
- The transcript rules accept the rows above, the notice of a cut response and
  every change of the prompt queue. They refused all of these before, so even a
  turn completed after one of them could not be stopped.
- A checkpoint of a Claude Code transcript no longer implies a completed last
  turn. It never proved one: both placements capture Claude Code only after the
  supervisor's acknowledged stop.

Considered and rejected: accepting a Claude Code transcript that has been quiet
for long enough. A retry waits up to about 40 seconds and a tool has no bound,
so that guesses. Accepting only the cases its transcript records would have left
a stop trapped after the commonest interruption, Esc on a slow reply.

As above, update the executor, checkpoint helper and runtime image together.

Revisit if Claude Code drops or renames its status record, which is not a
documented interface: an interrupted turn would then hold a stop again.
`TestStockClientsStopAndResumeAfterATurnThatDidNotComplete` and
`TestStockClientsAreNotStoppedDuringATurn` run the installed clients of the
agent image through these cases.

Implementation: [native supervisor](../../cmd/native-session/main.go),
[Claude lifecycle](../../cmd/native-session/claude.go),
[Claude transcript rules](../../internal/harness/claude_state.go),
[shared handoff](../../internal/harness/native_control.go),
[coordinator](../../internal/session/coordinator.go) and
[CLI](../../cmd/sproozi/session.go).
