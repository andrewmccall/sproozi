# Native launch and control

Controlled Docker and Kubernetes sessions share the `harness.NativeLaunch`
contract and control-reply checks. Each placement supplies fresh gateway access
and approved client connections. Checkpoints cannot supply provider credentials,
launch settings or upstream addresses.

## Launch settings

Task input, harness conversation ID, deadline, model options and trusted
instructions have the same meaning in both placements. A launch may have no
deadline: its JSON omits `deadline`, and the supervisor and checkpoint helper
take `--deadline none`, so the harness runs until stopped. A set deadline is
reached at its instant on the wall clock, the same rule in every component
(`internal/deadline`). Native transcript
observation has a 64 MiB limit, separate from the total checkpoint size limit.
Docker obtains gateway access through home. Kubernetes reads projected access
from fixed runtime-owned paths.

Each backend remains responsible for provisioning its resources, confirming
that writers have stopped and finalizing usage accounting.

## Control replies

The supervisor accepts `configure`, `activate`, `status`, `gate`, `quiesce`,
`attach`, `remote-on` and `remote-off`. It reports the states `unconfigured`, `prepared`, `active`,
`stopping` and `stopped`. These names are defined once in
`internal/harness/native_control.go`; placement journal phases are separate.

Sproozi checks the operation, state and expected harness conversation ID together.
The first launch can report an empty ID until the client creates its conversation.
Resume must use the checkpoint's exact ID. Only a stop can change it, to the
conversation the person moved to inside the agent.

Both placements run the same graceful handoff. They gate new input, then ask
`status` until it names the harness conversation (`threadId`) the stop keeps,
which it does once nothing runs in it, and record that ID when the launch named
none or another. The ID is recorded beside the launch; the launch itself never
changes. Only a checkpoint of that conversation is accepted. It is the one the
person is in: after `/clear`, `/new`, `/resume`, `/fork` or `/branch` that is
the one the command opened, once it has a turn
([ADR 0099](../adr/0099-a-stop-waits-only-for-evidence-of-unfinished-work.md)). Gateway access stays open until that point. Revoking access, confirming
that the writer stopped and finalizing usage remain backend steps.

Before a stop or move begins, the placement asks an `active` supervisor for its
`status`. Its `waiting` then names a dialog or question that only the person can
end, and the stop is refused with nothing changed. It is empty for a task, and for
Codex. With no answer within ten seconds the stop begins.

`quiesce` waits at most two minutes for the turn to end; past that it replies
`stopping` with `waiting`. A turn the harness's own records show as ended
counts, completed or not: one that failed on a provider error, a rejected key
or a spent budget, one the user interrupted, or a Codex `!` shell command. A
model call the harness is still retrying has not ended its turn. A task must
complete its own turn. The records are Codex's and Copilot's journals, and
Claude Code's lifecycle hooks, transcript and status record
(`sessions/<pid>.json`, of the process the supervisor started), which is `idle`
only between turns. A row these rules don't need, such as one a command or a
newer client writes, never holds a stop and never ends a turn. A prompt queued
behind the turn must have started and ended too: Codex's and Copilot's journals
must have been quiet for three seconds, with `waiting` such as `Codex's session
journal to settle` until then, and Claude Code's status record must be `idle`.
Once the turn ended it asks the harness to quit and waits at most 30 seconds,
or until a set deadline if sooner, for it to exit. A Codex still running then,
or whose full terminal input took no quit, is killed and waited for at most 3
more seconds, within the deadline.
When the kill ends it and the same ended turn is observed again,
`quiesce` replies `stopped` with the conversation and turn and an `exit`
whose reason is `forced-stop`, writes no exit report and exits 0, as after
any graceful stop
([ADR 0035](../adr/0035-bounded-graceful-stops-and-settled-input.md)). Claude
Code and Copilot are always stopped by a kill; the same waits apply to its
confirmation. A harness that exited by itself instead keeps its own exit code
and reason. If the turn observed after the kill differs, or the kill is not
confirmed, `quiesce` replies with an error and the supervisor reports the
cause `failed`; if the deadline passes first, the cause `deadline`. If a
`SIGTERM` or the deadline kills Codex while `quiesce` is asking it to quit,
or kills a turnless first visit, the reply is `stopping` with an error naming
that cause, as the exit report does, and the supervisor exits nonzero.
Claude Code and Copilot are ended by a kill once their turn is observed
ended, so a forced stop's kill that lands first ends them the same way:
the reply is `stopped` with the conversation and turn, which the placement
keeps, while the exit report names the forced cause and the supervisor
exits nonzero.

A kill can cut short a row the harness was appending to its conversation
file. The supervisor's observation refuses that file, so a Codex stop whose
observation after the kill met it fails with the cause `failed` and the error
`the forced stop left a native journal row unfinished; repeat the stop to
complete it with the completed turns kept`. Capture, which runs only after the
placement has confirmed the writer stopped, keeps the complete rows and leaves
the unfinished final one out, then validates them as usual. Repeating the stop
therefore finishes and keeps the visit's completed turns
([ADR 0061](../adr/0061-a-stop-survives-an-interrupted-write.md)).

A first visit with no task that the supervisor reports `turnless` records no
ID: `quiesce` stops the harness and replies `stopped` with `turnless` and no
`threadId`. Both placements then revoke access, confirm the writer stopped and
finalize usage as for any stop, but capture no checkpoint; the visit's files
become the session's workspace
([ADR 0032](../adr/0032-stopping-a-visit-with-no-native-conversation.md)). Only
that reply may end a stop without an ID.

`remote-on` switches on the harness's [remote
control](session-commands.md#remote-control) and replies at once with `remote`:
its `state`, and a fixed `reason`, the vendor's `link` or a `pairing` code. A
code is given out once; the next `remote-on` makes another. The caller repeats it
until the state settles. `remote-off` asks the harness to disconnect. Gating
input ends an attempt. The launch's `remoteName`, set by the placement when the
visit may have remote control, is the name the vendor shows. With it, Codex
runs as an app server on a private Unix socket and a terminal connected to it.
The app server is ready before the terminal starts, and a visit ends when
either exits.

Malformed, oversized or incompatible replies, including trailing data, leave
native state unconfirmed. A reply that says the client is quiet does not prove
container termination, finalized accounting or a valid checkpoint. Those checks
remain separate.

## Exit reports

When the harness ends without a graceful `quiesce`, the supervisor writes one
line to its standard output before it exits:

```text
sproozi-native-exit {"code":2,"cause":"exited","thread":"<id>","output":"<last lines>"}
```

| Field | Meaning |
| --- | --- |
| `code` | The harness's own exit code; `-1` when a signal ended it. |
| `cause` | Why the harness ended, decided once by the supervisor (below). Required. |
| `thread` | The conversation of an ended turn, when the supervisor observed one; a task's must have completed. In an interactive session that had none, or that the supervisor killed, the conversation the person had open, whatever its last turn's state. The placement still validates it. |
| `open` | `none` when the visit is known to have had no conversation. `unknown` when the supervisor couldn't find the open one, as when the conversation files can't be listed or finding it takes more than 10 seconds: `thread` is then the last one it knew, which the stop saves, and the session says that its conversation is lost, because the person may have left that one. Absent otherwise. |
| `output` | At most the last 20 terminal lines as plain text, at most 2,048 bytes. |

| `cause` | Decided when | Session after the stop |
| --- | --- | --- |
| `exited` | The harness exited by itself, including after input was gated for a stop that had not yet asked it to quit. | `failed` for a nonzero code, otherwise `retained`. |
| `deadline` | The supervisor stopped the harness at the execution deadline. | `retained`, with `"deadline": true`. |
| `terminated` | The supervisor received `SIGTERM` or `SIGINT`, as when its container is stopped. | `retained`; also `"deadline": true` when the host stopped it at the deadline. |
| `failed` | A graceful stop failed and the supervisor stopped the harness itself. | `retained`. |

A graceful stop writes no report. A stop that writes one (`deadline`,
`terminated` or `failed`) leaves the supervisor's own exit code nonzero even
when the harness exited 0. Both placements read the last
report from the agent's last 50 output lines and ignore a report without a
known `cause`, as from a supervisor built before the field existed; they then
use the container's exit code, and the host's clock decides `deadline`. The
Docker placement reads the agent container's output. The Kubernetes placement
reads the native container's output through `pods/log` (at most 64 KiB) when
it stops a visit whose native container already ended. It reports the
container as ended through `Exited` while the visit is still active, so the
cluster executor's exit sweep, or home's exit watcher through the placement
protocol's `exited` action, can stop it
([cluster executors](cluster-executors.md#noticing-an-exit)). A visit of a
interactive session binds the thread a report names. A task's does only when its
harness's state proves completion (Codex, Copilot). The report is a workload
diagnostic, never a writer fence or accounting fact.

A stop whose quiesce reply was lost, of a harness whose state proves
completion, is a graceful stop on both placements: the agent's container is
seen to end within about ten seconds, or a later stop finds it ended with
the supervisor's exit code 0 and no exit report in its output. No exit
is recorded, and the stop captures as any graceful stop does. A Claude Code
stop whose reply was lost is an exit
([ADR 0083](../adr/0083-a-stop-leaves-out-what-its-capture-refuses.md)).

### What a stopped visit keeps

Once the writer is fenced and usage sealed, both placements decide what the
stop keeps by one rule
([ADR 0083](../adr/0083-a-stop-leaves-out-what-its-capture-refuses.md)). "Started
from" is the checkpoint a resumed visit started from, or, for a first visit,
no checkpoint: the session keeps the workspace the visit started from.

| How the visit ended | Kept | If the stopped state is refused | If the capture fails otherwise |
| --- | --- | --- | --- |
| Graceful stop of an interactive session, with a conversation | A new checkpoint; a last turn without an end is marked unfinished | Its files, with the conversation it started from, if any; the stop finishes and says that the conversation is lost | The stop fails |
| Graceful stop of a task, with a conversation | A new checkpoint | What it started from; the stop finishes and says that the work is lost | The stop fails |
| The agent of an interactive session ended otherwise (it quit or crashed, or its deadline passed), with a conversation | A new checkpoint; its last turn may be unfinished | Its files, with the conversation it started from, if any | The stop fails |
| An interactive session without one: a graceful stop of a turnless first visit, or any other end | Its files, as the session's workspace | What it started from; the stop finishes and says that the work is lost | The stop fails |
| A task's harness exited, its state proves completion (Codex, Copilot) and it has a conversation | A new checkpoint | What it started from; the stop finishes | The stop fails |
| A task's harness exited, and its state does not prove completion (Claude Code) | What it started from, even when the visit bound a conversation before it exited | Nothing is captured | Nothing is captured |
| A task's harness exited before any conversation | What it started from | Nothing is captured | Nothing is captured |
| Sandbox ended, checkpoint helper included, before a capture | What it started from; the session is `failed` and says the work is lost | Nothing is captured | Nothing is captured |

When the files of an interactive session can't be saved either, because they exceed
the limit, the stop keeps what the visit started from and says that the work is lost.
With no room left to copy the Git history, in the helper's `/tmp` or on the session's
volume, that is always so: nothing since the last save can be kept.

The rows of an interactive session hold for every managed harness. The
placement asks the helper for `capture-interrupted` or `capture-files` instead of `capture-stopped`
([ADR 0101](../adr/0101-a-deadline-saves-the-work-as-it-was.md)). An
older helper, one that doesn't answer `version`, keeps what it kept before, inside
the same 10-minute budget. A conversation file of the open chat that the agent made
unreadable is read as the helper's owner can read it, with its mode put back after;
one that still can't be read is left out and named, the rest is saved, and the
session opens a new chat on resume and says so.

The stopped state is refused when the checkpoint helper's capture command
exits 65, or when what it returned does not validate in the placement's own
checks. The writer is fenced, so capturing again would be refused the same
way. The helper's exit codes
([checkpoint helper](../../cmd/checkpoint/README.md#capture-results)):

| Code | Meaning | Docker | Kubernetes |
| --- | --- | --- | --- |
| 65 | The stopped state was refused: no completed turn, or for Codex no ended one, as when the agent left its turn unfinished; another conversation; a conversation file the agent deleted, made unreadable or replaced, or a native directory that fails the safety checks; a failed continuity check; a state over the checkpoint bound. | Refused | Refused |
| 74 | The capture could not be carried out: the volume or the output failed. | The stop fails | The stop fails |
| 75 | A part of the save failed and is noted, such as Git killed for lack of memory. | Captures again | Captures again |
| 1 | Any other failure of the helper. It never makes the helper an older one: before its first try the stop asks the helper `version`, and only a helper that doesn't know that command, as one before 0.4.0, is an older one. | The stop fails, and is repeated | The stop fails, and is repeated |

Everything else fails the stop too, and repeating it captures again: the
stop's bound or an abort cutting the capture off, a helper that doesn't answer which
release it is, any other exit code, an exec or
Docker failure, a failed write. A capture whose helper is killed (code 137), as
when it runs out of memory, or that exits 75 is repeated by the same stop. A part of
the save that failed twice (the open chat, the workspace or the other chats) is left
out one step at a time, the smallest loss first: Git's history before the workspace's
files, the other chats before all but the open one, and the open chat last, which
then opens as a new chat. A stop that the person or a restart ends counts as no
failure. Without a deadline, a part that runs out of time is tried again with more
time; with one, the reason given is time. All tries of one stop share a budget of 10
minutes, on both placements: each try has less of what is left, and once that is under
4 minutes a part that runs out of time is left out at once. `status` shows the try
under `Waiting`; `stop --cluster` says at once that saving can take up to about 10
minutes. When the budget is spent, at most six more tries step down what fails, then
the stop fails with the reason and can be repeated. Each call to the helper is bound
by its own `--timeout` and 30 seconds more, the question of its release by 30 seconds
and an older helper's capture by the rest of the budget, so a helper whose output
nobody reads can't hold the stop past the budget either. A helper that ends because
it hangs past its own time gives the folders it opened their modes back first. A save that fails once the agent is
stopped leaves the session `stopping`, never `unknown-stop`: `status` says the last
try failed, and repeating the stop saves again. Under `Waiting`, the local `stop`
prints the same try as `status` each time it changes, and names `cancel` only when
nothing is being saved. When room is short, Git's history
is left out before the other chats, but only when the files need its room or that lets
one more chat in, and the other chats before the workspace's files and the open chat.
No room is kept for a chat that is left out anyway. A save that fails puts back
the modes of what it opened. After 10 failed tries the state counts as refused. A stop that kept
its files or what the visit started from still reports the visit's `exit`, and the
placement logs `Discarded the captured state of stopped visit ALLOCATION of
execution EXECUTION and kept the checkpoint it started from: ...` (or `the
workspace`) to the service's or the executor's log. A stop that fails on
every repeat, as a Kubernetes stop of a refused state with an older helper
image does, ends with `cancel`, or with a newer image.

Before a person's `stop` or `move` begins, the placement forecasts what the
checkpoint would lack, such as an unfinished merge, a file that can't be saved, a
file too large for the room, or Git's history when there is no room for it. If the
forecast leaves anything out, the command names it and does not begin, and the
session runs on; `--anyway` begins it all the same
([session commands](session-commands.md)). A stop that begins asks the agent to
quit once the turn has ended, and the capture of the fenced state saves what fits
and lists what it left out
([ADR 0103](../adr/0103-a-saved-session-holds-every-chat.md)).

A working-tree entry the capture refuses for its own content does not fail
the stop: the capture leaves it out, keeps everything else, and the
checkpoint lists it with its reason. That covers a symbolic link, anything
below one, an untracked nested repository (such as a `git clone` inside the
workspace) or a tracked file inside one, a file with setuid, setgid or sticky
permissions, an entry on another filesystem, a tracked file replaced by a
pipe or socket, an untracked name a checkpoint cannot restore on every
platform or that differs only in case from another path, and an
`--include-ignored` file that is no longer an ignored regular file. Nothing
left out is read, so a link out of the workspace stores nothing of its
target. A left-out tracked file is missing from the restored working tree,
which Git shows as deleted; a nested repository is left out whole, its
`.git` directory too. The checkpoint counts every entry left out and lists
the first 20 by path, each path cut to 200 bytes; `stop`, `status` and
`resume` print them
([session commands](session-commands.md#stopping-removing-and-recovering)). A
file or directory the capture can't read is left out and named too; one its own
user closed to themselves is opened and saved. Such a directory's mode is not
kept: a resume gives it 700, and it is named under "Left out" with the mode it
had. When Git's history can't be saved,
`.git` is the first entry listed. The files Git tracked are kept all the same,
also those `.gitignore` matches, and a resume adds them to the index as intent
to add (`git add -N`), so they stay tracked and the next stop keeps them. Names are saved as bytes, so a name that isn't
UTF-8 comes back unchanged on Linux; where the restoring disk can't hold it, as on
macOS, its invalid bytes are written as `%XX`. A name that differs only in case
from one already restored on such a disk goes under its first part with `.case2`,
`.case3` and on, up to `.case100`, after which the restore fails. Only a failure
of the volume or of writing the save, or a checkpoint over its byte or entry
limits, still fails the stop
([ADR 0083](../adr/0083-a-stop-leaves-out-what-its-capture-refuses.md)).

## Terminal attachment

The terminal sends raw bytes in bounded messages. Each input acknowledgement
reports how many bytes were written. The client retries only the unwritten part.
Disconnecting ends attachment; it does not stop the execution.

Output has a replay cursor and reports gaps. Reconnecting does not automatically
replay unacknowledged input. This private control API does not expose an ACP or
AHP endpoint. See [ADR 0014](../adr/0014-review-boundaries-and-native-contracts.md)
for the protocol alternatives and conditions for revisiting this choice.
Configured tool integrations use [MCP](configured-mcp.md).
