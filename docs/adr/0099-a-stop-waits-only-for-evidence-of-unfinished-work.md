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
| Any | A last row without its newline; terminal input not yet settled |
| Claude Code | Its status record says `busy`; a lifecycle hook started a turn or tool that has not ended; the last reply has a tool call without a result; a prompt is queued |
| Codex | A `task_started` with no end that names it; a tool call of the last turn without a result; a thread Codex started itself, such as a subagent, still in a turn |
| Copilot | A prompt with no end; an open model turn; a tool or `!` command that started and has not ended |

**Claude Code's status record must be its own.** The supervisor reads
`sessions/<pid>.json` for the process it started, as a bounded regular file,
following no link. A `claude` that the agent runs writes another file, which
says nothing about the session. When there is no record, a turn whose `Stop`
hook came and whose transcript records its end still stops. When the record is
unreadable, says a dialog is open or holds an unknown word, that is enough only
if nothing was typed since the last prompt. Any other stop waits, and says what
hides the answer. Corrected 2026-12-19: this first said that such a turn stops
whatever was typed. A `!` command or a compaction reports no hook and leaves no
row until it ends, and a dialog opened over it replaces `busy` with `waiting`,
so that stop killed it. The processes don't settle it either: a compaction has
none of its own.

**A stop keeps the conversation the person is in.**

- Claude Code: the one its status record names, which follows `/clear`,
  `/resume` and `/branch` at once.
- Copilot: of the sessions its process has marked in use, the one with the
  person's latest prompt. A fork or `/new` leaves two open. What ran in the
  older one goes on, so it must be idle too, and it can be written last.
  Corrected 2026-12-19: this first said the one written last, which lost the
  newer conversation when older work ended after its answer. Corrected again
  2026-12-19: Copilot writes prompts of its own as the same `user.message` rows,
  such as Autopilot's, which went on in the older session and lost the newer
  one. A person's prompt is one whose `source` is absent, `user`, a command's or
  an Autopilot objective's; any other source, known or not, is Copilot's, a
  schedule's, an automation's or an agent's. A session with no
  prompt of its own, or only refused ones, has nothing to keep: after `/new` or
  a fork without a prompt, the one before it is kept. A fork copies the rows of the session it continues, dated before its
  own start; a turn or tool still open in those belongs to that session. The
  process is the client, a child of the launcher that the supervisor starts.
- Codex: of the rollouts a person opened, the one whose last turn began last. A
  person opens one at the terminal or through the app server, whose clients'
  threads have source `vscode` and can run at the same time, so the others must
  have ended their turns too. Corrected 2026-12-19: this first said the rollout
  written last, with the same fault as for Copilot. Its
  first row says who started a thread, so a subagent's, a review's or a
  `codex exec`'s is never chosen.

A Copilot process that died records no end for its turn or `!` command. The next
one writes `session.resume` before its first prompt, and that ends them.

A stop reads the Codex rollouts written since the visit began, any of which may
be a running subagent's, and older ones only until it finds the conversation. It
lists at most 20,000 files and reads at most 64 MiB of first rows, about 3,000
threads of one visit. For a turn longer than the last 64 KiB of its rollout it
reads further back, in all at most eight times as much as one conversation may
hold. Beyond these bounds it keeps the conversation used last of those it read.
Corrected 2026-12-19: it first waited then, and nothing but `cancel` ended that.

A conversation with no turn yet, as straight after `/clear`, has nothing to
keep, so the one used before it is kept. Otherwise the checkpoint holds only the
conversation it names. A Codex fork stores only what came after it, so its
checkpoint also carries the rollouts it continues (`Bases`), each under the same
path and identity rules. The checkpoint's size bounds them together.

Codex also starts another rollout when the person goes back in a conversation
(Esc twice, or the same from another device). The new one keeps the thread's ID,
has an ID of its own in its name (`rollout-TIME-THREAD_ROLLOUT.jsonl`) and
continues an earlier rollout from the point they went back to. The conversation
is the thread's newest rollout by that name, as Codex itself chooses it, with
the rollouts it continues; the others are left out. A prompt that the person
took back still counts for which conversation they prompted last. If they went
back to the start and prompted nothing, the new rollout holds nothing, and the
conversation is kept as it was before. Corrected 2026-12-19: this first took a
thread to have one rollout and didn't recognise the second name, so a stop kept
the conversation as it was before the person went back and lost what followed.

Each time the person goes back adds a rollout to the chain, and a resumed
session carries the chain on. So no count bounds ordinary use. Codex starts each
rollout with its instructions, about 28 KiB, and the size limit comes first.
4,096 rollouts bound a home of tiny ones, whose restore writes and syncs each
file. Corrected 2026-12-19: the bound was 64, which a person can reach.

A conversation that can't be saved, because it is larger than any checkpoint or
its files are damaged, doesn't hold a stop once its turn has ended and its files
have been still for a few seconds. Input is paused during a stop, so the person
could do nothing about it, and `cancel` would discard the whole session. The stop
ends the agent, the session keeps what it started from, and says that the work
since is lost. One that a higher `maxCheckpointBytes` would save holds the stop
while the agent still runs
([ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md)). Corrected
2026-12-19: all of these first held the stop. The same holds for Claude Code and
Copilot.

**The execution's harness conversation ID can change, at a stop only.** The
supervisor names the conversation once nothing runs in it and input is gated.
The placement records that ID beside the launch, which never changes, before it
asks the harness to quit, and takes only a checkpoint of that conversation. The
coordinator makes it the execution's, and the next visit resumes it. No other
message changes it. Once named, the stop keeps that conversation or finishes
nothing: it is never then treated as having none. A resumed visit's stop also
waits if an executor that doesn't ask for the name, v0.3.2 or before, would lose
a conversation the person moved to. Each visit's stop must still prove its own launch,
incarnation, writer fence and receipt. The ID selects one file in a home the
agent could already write, so it grants nothing.

**A stop that only the person could end is refused before it begins.** Added
2026-12-19. Claude Code's record doesn't say what runs behind an open dialog, so
a stop waits for one opened by `/model` as for one over a running `!` command.
Copilot's question to the person (`ask_user`) is a tool that hasn't ended. A
stop pauses input first, so nobody could then close either, and the only way out
was to cancel and lose the work. The coordinator now asks the placement before
it records or pauses anything, and the supervisor answers through `status`. If a
dialog or question is open, `stop` and `move` change nothing, and the message
says to attach, close or answer it, and try again. The answer comes from the
sandbox, so it can only refuse, never allow: with no answer in ten seconds, or
from an older executor, the stop goes on as before. `cancel` and a passed
deadline never ask. Tasks are never refused, as no person answers them.

**A stop that nothing could carry out is refused before it begins.** Added
2026-12-21. A Docker stop that found one of the visit's containers differing
from what the placement made failed after the coordinator recorded it, so the
session ended as `unknown-stop` and the person was told "the outcome is
unknown", though nothing had been stopped or changed. The placement's
`CannotStop` check now runs before the coordinator records the stop or move, as
the dialog check does, and also when a deadline passed: nothing could stop the
visit safely, and recording the stop would only hide that. The session runs on
with its last save, and the reply names the container and the repair. The same
check opens the placement's own stop, so one found after the stop was recorded
leaves the session `stopping`, which stopping again continues. A container the
placement can't look at is left to the stop, as before.

**Codex is quit the same way from any screen.** Added 2026-12-19. The keys were
typed after Ctrl+U, with Enter 300 ms later. An unsent `!` draft made `/quit` a
shell command, an open menu swallowed it, and a Codex that stalled read the Enter
as a line break. The supervisor now sends Ctrl+C, Ctrl+U, Backspace, a pasted
`/quit` and Enter in one write. Claude Code and Copilot are ended by a kill, which
needs no keys.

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
  Codex fork, or of a conversation the person went back in, needs a checkpoint
  helper and agent image with this change, and an older executor or coordinator
  refuses a stop that names another conversation. Update the executor, checkpoint
  helper and agent image together.
- What the person took back can still be in a checkpoint: a rollout that the
  conversation continues is kept whole, as a fork's is. The agent doesn't get it.
- Codex records nothing when `/resume` reopens an earlier conversation. Until
  the next prompt there, a stop keeps the one prompted last.
- After a `/resume` inside Copilot, as inside Codex, the stop keeps the
  conversation prompted last until the person prompts in the one they went back
  to.
- Copilot dates a prompt queued during a turn when it delivers it. One queued in
  a conversation the person then left can make a stop keep that conversation
  instead of the newer one. The journal looks the same if the person went back
  and queued it there, when keeping that one is right. This is a known limit of
  0.4.0.
- If Copilot exits by itself, a session that a `copilot` run by the agent left
  behind during the last turn can be taken for the person's: its marks are gone,
  and it has the later prompt.
- The refusal above also applies while a turn runs behind the dialog or
  question, as the stop would meet it when the turn ends. A dialog Claude Code
  opens after input was paused still holds the stop, which names it. The person
  can then only keep waiting or cancel. Giving input back would need a way out
  of `stopping` in the supervisor, both placements and the coordinator.
- Codex can ask a question too. A stop waits for it as for any unfinished tool,
  without the refusal.
- A process left running in the background by a turn that ended is not waited
  for and ends with its container, as before. Claude Code's own background tasks
  stay disabled, so its subagents run within a turn and hold the stop like any
  tool
  ([ADR 0102](0102-claude-code-has-its-file-tools-subagents-and-the-repositorys-instructions.md)).
- A stop of a resumed visit may now wait twice, once for the conversation and
  once for its end, as a first visit's always could. The request timeouts
  already allow for both.

Revisit if a client offers a supported way to ask which conversation is open and
whether it is idle, or if people need more than the last conversation kept.

After 0.4.0, revisit the assumption itself. Choosing the current conversation
from the journals has gone wrong three times: a turn that ended late, Copilot's
own prompts and a queued prompt. A stop should keep every conversation that was
open in the visit, so a wrong guess decides only which one opens first and
nothing is lost. That reverses the alternative rejected above.

Evidence: `TestStockClientsStopAfterAnyCommand` types each command into the
installed clients of the agent image, with and without another prompt, stops,
restores into a fresh home and resumes.
`TestStockCodexStopsAfterGoingBack` does so after going back in Codex.
`TestStockClientsAreNotStoppedDuringAShellCommand` and
`TestStockClientsAreNotStoppedDuringATurn` show the stops that must wait.
`TestStockCodexQuitsWhateverIsOnItsScreen` quits the installed Codex from its
drafts and menus, running and stalled.

Implementation: [Claude transcript](../../internal/harness/claude_state.go),
[Codex rollouts](../../internal/harness/codex_state.go),
[Copilot journal](../../internal/harness/copilot_state.go),
[supervisor](../../cmd/native-session/main.go) and
[shared handoff](../../internal/harness/native_control.go).
References: [native control](../reference/native-control.md),
[session commands](../reference/session-commands.md#stopping-removing-and-recovering).
