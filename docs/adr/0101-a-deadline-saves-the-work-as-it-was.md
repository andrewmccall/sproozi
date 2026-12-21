# 0101: A session's work is saved as it was, however its agent ended

Status: accepted
Date: 2026-12-19

Amends [ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md), rules 1
to 6, for an interactive session, and adds what rule 1a doesn't save. Amends
[ADR 0038](0038-exited-agents-and-one-recovery-path.md) on what an exit keeps, and
[ADR 0032](0032-stopping-a-visit-with-no-native-conversation.md) on what a stop
without a conversation keeps. Extends
[ADR 0064](0064-the-supervisor-alone-stops-a-harness-at-its-deadline.md) and
[ADR 0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md), and uses
the time [ADR 0100](0100-an-expired-cluster-session-is-saved-before-its-sandbox-goes.md)
gives a cluster.

## Problem and constraints

What a session kept at its deadline depended on its harness and on luck. Codex
and Copilot kept a conversation whose last turn had ended. Claude Code's state
does not prove that, so a Claude Code session lost its files and conversation
even when its agent was idle. With any harness, a session in the middle of a
turn lost everything since the last checkpoint, files included.

A deadline must behave the same for every harness: stop the agent, save the
work, resume later. A cut turn must never read as a completed one, and an
ordinary `stop` must still wait for a running turn. The sandbox is not trusted
to say which of the two happened.

Quitting the agent had the same gaps. On the person's own machine, `/exit`,
`/quit` or Ctrl-D is the ordinary way to leave it and loses nothing. Measured
with the stock clients, Claude Code lost everything on `/exit`, even when idle,
and Copilot lost everything when it was quit during a turn.

## Decision

**Stop at the deadline, save afterwards.** The supervisor kills the harness at
the deadline, as before, and then reads the journals to report the conversation
the person had open. The agent writes those, so nothing it wrote may put off the
kill: before it, the supervisor only notes which sessions a running client has
marked open, for at most 250 ms. It also bounds the lookup afterwards, at 10
seconds, because a process that left the client's group runs until the supervisor
ends. Once
the writer is fenced, the placement captures the files as they are on disk and
the conversation up to the interruption.

**However the visit ended, it is saved the same way.** It makes no
difference whether the deadline passed, the person quit the agent, it crashed,
its container was stopped or `stop` ended it. The placement needs a session rather
than a task, and its own proof that the agent's container has ended. It doesn't
have to believe the sandbox about why the agent ended: the capture runs only on a
fenced writer, applies every limit, and marks a last turn without an end as
interrupted whatever the report says. The report only names the open
conversation, which is validated. Only a report that says so means that there was
no conversation. One that couldn't be found counts as lost, even if the last known
one is saved, because the person may have left it. `status` still
tells the endings apart: a crash, which is a nonzero code, leaves the session
`failed` with its code and last output, and quitting leaves it `retained`.

An ordinary `stop` still waits for a running turn before it ends the agent, and for
a higher limit or more room if only that saves the work
([ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md), rule 1a). A
deadline waits for none of them. Once the agent has ended nothing more can be waited for,
so if a turn still has no end it is kept as interrupted instead of being refused.
That never replaces the wait: a stop ends no agent whose turn can still finish.
A task must prove its result, so it uses `capture-stopped`, which refuses such a
turn, and what it keeps is unchanged. `cancel` still discards the work.

**The helper marks the cut turn.** `capture-interrupted` accepts a final turn
without an end and records it as interrupted in the conversation state and in
the checkpoint's metadata. The marked state is valid only for that turn. A visit
that resumes it and stops before another prompt keeps the same turn; any other
running turn still holds the stop.

**What cannot be saved does not take the rest with it.** If the conversation
does not validate or is too large for `maxCheckpointBytes`, the checkpoint has the new files and the conversation as last
saved. A visit with no conversation, which nobody prompted or whose only turns failed,
keeps its files as the session's workspace, whether `stop`, its deadline or the person ended it.
When the files alone can't be saved either, the session keeps what it started from.
That is so when they exceed the limit, and always when neither the helper's `/tmp`
nor the session's volume has room to copy their Git history: then nothing since the
last save can be kept.
The exit's `lost` field says `conversation` or `all`, and `status` says so. Each
placement records the checkpoint, the conversation it holds and `lost` in one
write, so they always agree. That decision is final: a stop repeated after a crash
reads it rather than capturing again, so a crash cannot hide a loss.

**Docker holds the checkpoint helper for the same 5 minutes.** The helper ends
itself at `session.SaveGrace` after the deadline, as on a cluster. The service's
exit sweep saves the work in that time and repeats a save that fails.

The deadline is wall-clock time, but these 5 minutes count only while the
computer is awake, from when the helper first sees their start on the wall clock.
A laptop closed overnight still has all of them in the morning. The supervisor and
the service stop the agent within seconds of waking, as before, and the gateway
already refuses it. The helper uses the kernel's monotonic clock, which nothing in
a sandbox can change, so the time stays fixed. The service counts the time it
repeats a failed save for in the same way, from when it first finds that save due.
A cluster is unaffected: its controller counts wall-clock time and deletes the
Pod. The helper's command is unchanged, so an older helper keeps the wall clock.

When the helper has ended at its own time, the end of the grace, the session ends
as an unsaved one does on a cluster: `failed`, with a message, and resumable from the
last save. A helper that ended before its time, killed alone or out of memory, says
nothing about the work: while the volume is there, the stop replaces it with a new one
on the same volume, at most twice within the stop's budget, and saves. A helper that
v0.3.2 or earlier created ends at the deadline itself, inside the grace, so its
session is saved the same way. On a cluster a helper killed alone is not yet replaced;
that needs a new Pod on the volume, which slice 4 proves on Kind.

**One rule, one fact per harness.** Both placements run the same loop
(`session.Keep`). A harness supplies its adapter's `open`, which names the open
conversation, and a `CaptureState` that accepts an unended final turn. Guards
fail for a managed harness without either.

## Alternatives

- **Interrupt the turn shortly before the deadline.** It takes time from the
  person, needs a working interrupt key in every client and dialog, and fails
  with a client that hangs.
- **Accept a cut turn only at a deadline that the placement's clock confirms.**
  The first version did. The clock protected nothing, because the helper marks a
  cut turn whatever the cause, and a person who quit during a turn lost it.
- **Move the deadline by the time slept.** The deadline bounds the agent's access
  and spending, so it stays wall-clock time.
- **Only tell the person that quitting loses the work.** On their own machine it
  loses nothing.
- **Write an end for the cut turn.** Sproozi would invent native records. The
  stock clients resume the journal as it is.
- **Keep only the files of a cut turn.** The person would lose the prompt and
  the finished tool calls that explain them.

## Consequences and limits

- Text that a client had streamed but not yet written to its journal is lost.
  None of the three harnesses writes part of an answer.
- A tool that was running is cut off; its files are saved in whatever state it
  left them.
- A service that is down for all of the 5 minutes loses the work since the last
  save.
- A service that restarts repeats a failed save for another 5 minutes. The helper
  doesn't wait for it: without a helper, a repeat only ends the session.
- A task's deadline still ends it with nothing to resume.
- An agent that exits before its first prompt, as on an argument it rejects, also
  has its files captured. If that capture fails, the stop fails and is repeated.
- An older helper does not know the new commands. The placement asks each helper
  `version` before its first try, and only one that doesn't know that command is
  an older one; how a try ends never decides it. It then falls back to
  `capture-stopped`, inside the same budget, which saves a conversation whose last
  turn ended. A cut
  turn loses the visit's work and `status` says so; no session stays `active`.
- A client of v0.3.2 or earlier refuses an answer with a field it doesn't know, so
  an executor leaves `checkpointInfo.interrupted` and `exit.lost` out of its
  answers to one. It still can't import a checkpoint with an interrupted turn
  from a `pull` or a `move`, and calls the checkpoint invalid.
- When a visit that resumed a conversation ends without any exit report, as when
  the supervisor itself is killed, nothing says whether the person had moved to
  another conversation. The stop then captures the resumed one, and can't say
  that another was lost.
- For the same reason, upgrade home and the cluster together
  ([ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md)).

Revisit if a harness cannot resume its own journal after a kill, or starts to
write partial answers.

Evidence: `TestEveryManagedHarnessIsSavedAtItsDeadline`,
`TestAGracefulStopKeepsWhatItCan`, `TestAStopOfAnUnpromptedSessionKeepsItsFiles` and `TestADeadlineKeepsWhatItCan`, on
both placements; `TestEveryHarnessSavesAConversationHoweverItWasLeft` for the format;
and `TestStockClientsAreSavedAtTheirDeadline`, which kills the installed clients
while idle, in a dialog, streaming, waiting, running a tool and running a "!"
command, and resumes them.
`TestEveryEndingIsToldAsItIs` runs every cause, an exit by the person and a crash
among them, conversation, state and clock over
both placements, and `TestAnUnreadableHomeIsNotNoConversation` a home that hides
its conversation. `TestTheAgentCannotPutOffItsDeadline` fills a home with journals.
`TestAVisitWhoseHelperEndedUnsavedEndsHonestly` covers the helper's end and
`TestAFailedSaveAtTheDeadlineIsRepeated` the repeated save.
`TestHeldCountsOnlyTimeAwake` steps the wall clock past the helper's time.
`make verify-session-deadline` runs the stock clients past real deadlines on
Docker, with the service running, with a save that fails, and with the service away for
a while and too long, and quits them with their own commands in the middle of a turn. It also ends
sessions that nobody prompted, by a deadline, a quit and a `stop`.

Implementation: [the rule](../../internal/session/kept.go),
[capture](../../internal/checkpoint/archive.go),
[adapters](../../cmd/native-session/launch.go).
References: [native control](../reference/native-control.md),
[session commands](../reference/session-commands.md).
