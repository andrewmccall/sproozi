# 0099: A stop waits only for evidence of unfinished work

Status: accepted
Date: 2026-12-19

Replaces the strict transcript contract of
[ADR 0011](0011-native-session-compatibility-and-completion.md), the rule in
[ADR 0035](0035-bounded-graceful-stops-and-settled-input.md) that an unknown
record blocks a stop, and the rule in
[ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md) that the supervisor
never follows a conversation Copilot opened itself.

## Problem and constraints

A stop read the harness's own conversation file against a list of every row the
pinned client was known to write. People type commands inside their agent, and
many add a row. With the stock Claude Code 2.1.348, after one finished turn,
`/context`, `/rename`, `/model`, `/login`, `/effort`, `/compact`, `/memory`,
`/export`, `/clear` or `! echo hi` made every later stop wait for a transcript
"to settle" that never would. Each client release added rows, and each addition
to the list fixed one of them.

Commands also move the person to another conversation. The supervisor kept the
one it had launched, so after `/clear` and another prompt Claude Code and Codex
could not be stopped, and Copilot's stop kept the old conversation and lost the
new one without a word.

A stop must still never end a running turn, or take an unfinished one for a
finished one.

## Decision

**What a stop needs to know.** That no turn, tool, `!` command, compaction or
queued prompt runs; which conversation the person is in; that conversation's
last turn and answer; and that its file is whole, bounded and can be restored.
Only a row that bears on one of these is read. Any other row, or part of a row,
is kept as it is and decides nothing. An unknown row never holds a stop by
itself, and never ends a turn.

What still holds a stop, as evidence of unfinished work:

| | Evidence |
| --- | --- |
| Any | A last row without its newline; a file that is not whole JSON rows, is over its bound or is not a regular file; terminal input not yet settled |
| Claude Code | Its status record says `busy`; a lifecycle hook started a turn or tool that has not ended; the last reply has a tool call without a result; a prompt is queued |
| Codex | A `task_started` with no end that names it; a tool call of the last turn without a result; a thread Codex started itself, such as a subagent, still in a turn |
| Copilot | A prompt with no end; an open model turn; a tool or `!` command that started and has not ended |

**Claude Code's status record must be its own.** The supervisor reads
`sessions/<pid>.json` for the process it started, as a bounded regular file,
following no link. A `claude` that the agent runs writes another file, which
says nothing about the session. When the record is missing, unreadable, says a
dialog is open or holds an unknown word, a turn whose `Stop` hook came and
whose transcript records its end still stops. Any other stop waits, and says
that the record does not show whether a turn runs.

**A stop keeps the conversation the person is in.**

- Claude Code: the one its status record names, which follows `/clear`,
  `/resume` and `/branch` at once.
- Copilot: the session its process has marked in use, the one written last when
  a fork leaves two.
- Codex: the rollout written last of those a person opened at the terminal. Its
  first row says who started a thread, so a subagent's, a review's or a
  `codex exec`'s is never chosen. Write time only orders the person's own.

A conversation with no turn yet, as straight after `/clear`, has nothing to
keep, so the one used before it is kept. Otherwise the checkpoint holds only the
conversation it names. A Codex fork stores only what came after it, so its
checkpoint also carries the rollouts it continues (`Bases`), each under the same
path, size and identity rules.

**The execution's harness conversation ID can change, at a stop only.** The
supervisor names the conversation once nothing runs in it and input is gated.
The placement records that ID beside the launch, which never changes, before it
asks the harness to quit, and takes only a checkpoint of that conversation. The
coordinator makes it the execution's, and the next visit resumes it. No other
message changes it, and each visit's stop must still prove its own launch,
incarnation, writer fence and receipt. The ID selects one file in a home the
agent could already write, so it grants nothing.

**A stop that can't finish says why.** The wait text travels to the person from
both placements, and a cluster session's `problem` now carries it instead of
always blaming the current turn.

## Alternatives

- **Add the missing rows to the list.** It fixes today's client only. The list
  protected no boundary: the agent can write the file, and
  [ADR 0011](0011-native-session-compatibility-and-completion.md) already
  treats it as history that grants nothing.
- **Trust Claude Code's status record alone.** It is not a documented interface.
  Losing it would hold every stop, so the hooks and transcript still suffice for
  an ordinary finished turn.
- **Refuse to follow another conversation, and say so.** The person would have
  to find the old one again, with input paused, or lose the new one.
- **Keep every conversation of a visit.** Checkpoints would grow with each
  `/clear`, and a resume opens one. The older one is dropped, as the docs say.
- **Name Codex's current thread from its state database.** It is an index whose
  schema changes with releases; the rollout's first row is part of what is
  already kept.

## Consequences and limits

- Checkpoints written before this change restore unchanged. A checkpoint of a
  Codex fork needs a checkpoint helper and agent image with this change, and an
  older executor or coordinator refuses a stop that names another conversation.
  Update the executor, checkpoint helper and agent image together.
- Codex records nothing when `/resume` reopens an earlier conversation. Until
  the next prompt there, a stop keeps the one prompted last.
- A Claude Code turn interrupted before any output and followed by a dialog
  left open can't be told from a running one. The stop waits and names the
  dialog.
- A process left running in the background by a turn that ended is not waited
  for and ends with its container, as before. Claude Code's own background tasks
  stay disabled.
- A stop of a resumed visit may now wait twice, once for the conversation and
  once for its end, as a first visit's always could. The request timeouts
  already allow for both.

Revisit if a client offers a supported way to ask which conversation is open and
whether it is idle, or if people need more than the last conversation kept.

Evidence: `TestStockClientsStopAfterAnyCommand` types each command into the
installed clients of the agent image, with and without another prompt, stops,
restores into a fresh home and resumes.
`TestStockClientsAreNotStoppedDuringAShellCommand` and
`TestStockClientsAreNotStoppedDuringATurn` show the stops that must wait.

Implementation: [Claude transcript](../../internal/harness/claude_state.go),
[Codex rollouts](../../internal/harness/codex_state.go),
[Copilot journal](../../internal/harness/copilot_state.go),
[supervisor](../../cmd/native-session/main.go) and
[shared handoff](../../internal/harness/native_control.go).
References: [native control](../reference/native-control.md),
[session commands](../reference/session-commands.md#stopping-removing-and-recovering).
