# Checkpoint helper

`checkpoint` saves a stopped visit's Git workspace and every chat its agent wrote,
and restores them for the next visit. Build it into the agent image at
`/usr/local/bin/checkpoint`. The placement owns admission, storage, proving that
the agent stopped and activation. This command never infers that the agent
stopped from a chat file, a hook or a process exit.

A saved session is a tar stream compressed with zstd (format version 3,
[ADR 0103](../../docs/adr/0103-a-saved-session-holds-every-chat.md)). Its first
entry, `sproozi.json`, names the harness, the chat that was open, what the save
holds and what it left out; the workspace's parts follow under `workspace/`, then
each chat file under `chats/`, at its path below the agent's home. It never holds
sign-ins, settings, hooks or the client's databases. Version 1 and 2 files, which
releases before 0.4.0 wrote, still restore, with their one chat.

## Commands

| Command | What it does |
| --- | --- |
| `hold --deadline TIME` | The helper container's first process. It keeps its private directory, `/tmp/sproozi-checkpoint`, and its control socket, which the agent's container never mounts. The deadline ends it: the execution's for a task, and 5 minutes after it for an interactive session. |
| `keep --deadline TIME` | A container that only holds the visit's volume, mounted read-only, with no network and no capabilities. A Docker volume is memory that only a container that mounts it keeps, so each visit starts one with its agent and keeps it until its save is recorded. |
| `version` | Prints the format the helper saves, `3`. A helper before 0.4.0 refuses the command, which is how a placement knows it. |
| `prepare --harness KIND --sha256 DIGEST --max-bytes N < saved` | Restores a saved session into `/workspace/session`: `workspace` and the harness's directory (`codex`, `claude` or `copilot`), with every chat at its path. `N` is the room it may fill, the session's volume. It writes a receipt, `restore.json`, first as `restoring` and then as `restored`; a repeated `prepare` of the same digest restores nothing again, and one of a `restoring` receipt restores again. |
| `adopt --harness KIND --sha256 DIGEST [--thread ID]` | A helper that replaced one which ended takes over its acknowledged restore, which the placement names. It checks only that the pair of folders is there. A volume without the restored pair, or with something else in its place, ends with 66: the volume's work is gone. A receipt for another restore ends with 1. |
| `check --harness KIND --home DIR --workspace DIR --max-bytes N` | Runs beside the agent and prints, as JSON, what a save of the workspace would leave out. |
| `capture --harness KIND --home DIR --workspace DIR --max-bytes N [--max-packed M] [--thread ID] [--newest] [--proven] [--hurried] [--timeout DURATION] [--include-ignored FILE]...` | After the placement proved the agent stopped, writes the saved session to stdout. `--hurried` says the time left allows no other try that is as long. `--timeout` is the longest the try may take (4 minutes by default, 30 for the other commands that take it, at most 1 hour); a command that hangs past it by 10 seconds ends by itself, a capture with 75. |
| `restore --harness KIND --destination DIR --max-bytes N < saved` | Restores into an absent folder owned by the caller, for inspection. It starts nothing and writes no sign-in. |
| `finish` | Tells the helper's first process that the save is recorded, after which it ends. It proves nothing about the agent. |

## What a capture saves

`--max-bytes` is the room a save may hold, the session's volume; `--max-packed`,
if given, bounds the file it writes, the placement's `maxCheckpointBytes`. One room
plan keeps, in order, the open chat, the working files, the other chats by last
use, and Git's history, which goes only when that lets another chat in. The
packed size is only known once written, so a capture with `--max-packed` counts a
first pass, and passes for less room leave out more in the plan's order until the
file fits; it then writes from the same prepared workspace and fails the try if
the size differs, so the file never passes its bound. What is left out is named in
`sproozi.json` with its reason.

`--thread` names the chat that was open, and `--newest` opens the one written
last when the agent ended without saying. `--proven` is a task's: it refuses a
chat whose last turn did not end. A working-tree entry the capture refuses for its
own content, such as a symbolic link or a nested repository, is left out and
named rather than failing it; so is a chat that can't be read, or a link among the
chats. `--include-ignored` repeats for each ignored file to save as well.

### Capture results

The exit codes are defined in `internal/checkpoint/exit_codes.go`, which the
placements import:

| Code | Meaning |
| --- | --- |
| 0 | The saved session is on stdout, including when it left something out. |
| 65 | The state was refused: capturing again finds the same, such as a task's chat whose last turn did not end, or a workspace whose least that a save keeps is still over its bounds. |
| 74 | The capture could not be carried out, such as an I/O error. Repeating it may succeed. |
| 75 | A part failed, such as Git killed for want of memory, and is noted in `/tmp/sproozi-checkpoint/notes`. Capture again: a part that failed twice is left out and named, the least loss first. |
| 137 | The helper was killed. The placement starts another try on the same volume. |

`prepare` fails with 73, `adopt` with 66 when there is nothing to take over, and
every other failure, including `check`, `restore` and an `adopt` that finds a receipt for another restore, is 1, as for every command of a helper before 0.4.0. The
reason is on stderr after the prefix `Checkpoint operation failed:`
(`checkpoint.HelperFailurePrefix`).

## Memory

A restore's files are in the volume's memory, which counts as the helper's, so a
Docker placement gives the helper the volume and 256 MiB, and at least 512 MiB.
The helper's own heap is kept near 256 MiB; compression needs an 8 MiB window each
way. Git's objects are copied to `/tmp`, or to the volume when they don't fit.

## Finishing

The helper's exit ends its container, which can kill `finish` before its exit
status reaches the placement. After it replies, the helper waits for `finish` to
read the reply, at most 10 seconds, and then exits 0. It exits 0 only after a
finish: its deadline, `SIGTERM` and every error exit 1. A Kubernetes stop whose
`finish` exec fails anyway is complete when the Pod shows this container ended
with code 0 within 15 seconds
([ADR 0068](../../docs/adr/0068-a-lost-finish-is-proven-by-the-helpers-end.md)).

See also [ADR 0083](../../docs/adr/0083-a-stop-leaves-out-what-its-capture-refuses.md),
[ADR 0101](../../docs/adr/0101-a-deadline-saves-the-work-as-it-was.md) and the
[mobility fixture](../../hack/verify/session-mobility/README.md).
