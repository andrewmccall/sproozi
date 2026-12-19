# 0101: A deadline saves every session's work as it was

Status: accepted
Date: 2026-12-19

Amends [ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md), rules 1
to 6, for an interactive session stopped at its deadline. Extends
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

## Decision

**Stop at the deadline, save afterwards.** The supervisor kills the harness at
the deadline, as before, and reports the conversation the person had open. Once
the writer is fenced, the placement captures the files as they are on disk and
the conversation up to the interruption.

**Only a deadline the trusted side confirms reaches this capture.** The
placement needs the exit report's `deadline`, its own clock past the launch's
deadline (allowing one minute of skew), and a session rather than a task. Any
other stop uses `capture-stopped`, which refuses a turn without an end.

**The helper marks the cut turn.** `capture-interrupted` accepts a final turn
without an end and records it as interrupted in the conversation state and in
the checkpoint's metadata. The marked state is valid only for that turn. A visit
that resumes it and stops before another prompt may keep the same turn, named by
the checkpoint it started from; any other running turn still holds the stop.

**What cannot be saved does not take the rest with it.** If the conversation
does not validate, the checkpoint has the new files and the conversation as last
saved. A visit that never had a turn keeps its files as the session's workspace.
The exit's `lost` field says `conversation` or `all`, and `status` says so.

**One rule, one fact per harness.** Both placements run the same loop
(`session.Keep`). A harness supplies its adapter's `open`, which names the open
conversation, and a `CaptureState` that accepts an unended final turn. Guards
fail for a managed harness without either.

## Alternatives

- **Interrupt the turn shortly before the deadline.** It takes time from the
  person, needs a working interrupt key in every client and dialog, and fails
  with a client that hangs.
- **Let the supervisor say that the capture may be loose.** The supervisor runs
  in the sandbox. A hostile one could have a running turn saved as ended by an
  ordinary stop.
- **Write an end for the cut turn.** Sproozi would invent native records. The
  stock clients resume the journal as it is.
- **Keep only the files of a cut turn.** The person would lose the prompt and
  the finished tool calls that explain them.

## Consequences and limits

- Text that a client had streamed but not yet written to its journal is lost.
  None of the three harnesses writes part of an answer.
- A tool that was running is cut off; its files are saved in whatever state it
  left them.
- A task's deadline still ends it with nothing to resume.
- An older helper does not know the new commands. The placement falls back to
  `capture-stopped`, which saves a conversation whose last turn ended. A cut
  turn, or a first visit without a conversation, loses its work and `status`
  says so; no session stays `active`.
- An older `sproozi` refuses a checkpoint with an interrupted turn, and an exit
  with `lost`. Upgrade home and the cluster together
  ([ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md)).

Revisit if a harness cannot resume its own journal after a kill, or starts to
write partial answers.

Evidence: `TestEveryManagedHarnessIsSavedAtItsDeadline`,
`TestOnlyAPassedDeadlineSavesARunningTurn` and `TestADeadlineKeepsWhatItCan`, on
both placements; `TestEveryManagedKindKeepsAnInterruptedTurn` for the format;
and `TestStockClientsAreSavedAtTheirDeadline`, which kills the installed clients
while idle, in a dialog, streaming, waiting and running a tool, and resumes them.

Implementation: [the rule](../../internal/session/kept.go),
[capture](../../internal/checkpoint/artifact.go),
[adapters](../../cmd/native-session/launch.go).
References: [native control](../reference/native-control.md),
[session commands](../reference/session-commands.md).
