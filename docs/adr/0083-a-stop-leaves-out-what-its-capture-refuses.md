# 0083: A stop leaves out what its capture refuses; one exit rule for both placements, and exits over the wire

Status: accepted
Date: 2026-12-05

This record replaces [ADR 0062](README.md#removed) (2026-11-16). Rules 1 to 6
are ADR 0062's and still hold; rule 7, its alternatives, tradeoffs and
revisit conditions are new. ADR 0062 chose that a workspace capture refuses
for its own content fails the stop, and named ending such a stop as its
revisit condition. Review found that ordinary agent actions trigger it, so
rule 7 changes that choice.

## Problem and constraints

### A stop that a workspace entry fails for ever

Capture refuses a workspace that holds an untracked symbolic link, or a
`git clone` of another repository left untracked inside it: the first is
`unsupported selected path "link"`, the second `invalid file path
"vendor-src/"`, since Git lists an untracked nested repository as its
directory with a trailing slash. Both are ordinary agent actions. The helper
exits 74, the stop fails, and the writer is fenced, so every retry fails the
same way. The only command that ends it is `cancel`, which keeps nothing from
the visit and leaves the session unresumable. [ADR 0060](0060-no-state-waits-on-a-deadline-to-end.md)
says no state may have only an exit that destroys the session.

Constraints: nothing capture refuses for safety is stored, and restore must
accept every checkpoint capture produces; a whole-checkpoint failure (an
unreadable root, an unwritable store, a byte or entry limit on the whole
checkpoint, anything in Git's history or index) still fails the stop; `run`
keeps refusing such a workspace before anything starts.

### One exit rule and exits over the wire (ADR 0062)

A managed harness can end by itself: the user typed `/exit`, it crashed, or
its deadline passed. The visit must still be stopped and settled, and what it
keeps must not depend on where it ran. [ADR 0038](0038-exited-agents-and-one-recovery-path.md)
set the rule on Docker, and its Kubernetes clarification of 2026-11-14 said
the Kubernetes placement now "stops as Docker does" and "still never claims a
conversation from a stopped container". Review of neighbouring changes found
three places where that was not so:

- **A capture that failed after a recorded exit failed every retry.** The
  Kubernetes placement returned the capture error for a visit with a recorded
  exit, such as a Codex visit that exited mid-turn, on every retry, so the stop
  never finished and the session could only be cancelled. Docker keeps what
  the visit started from. [ADR 0061](0061-a-stop-survives-an-interrupted-write.md)
  listed this as a limit outside its decision.
- **A conversation could be claimed from a stopped container.** A first
  Claude Code visit whose stop bound its conversation and answered
  `turn_pending`, and whose harness then exited, took the Kubernetes stop's
  capture arm. Claude Code's state does not prove that its last turn
  completed ([ADR 0011](0011-native-session-compatibility-and-completion.md)),
  so that checkpoint could hold a turn cut short.
- **Home never noticed an exit on a cluster.** Home's exit watcher asks a
  placement through an optional `Exited`. Only Docker had it: the protocol
  client home uses to reach a remote executor had no such action. A visit home
  moved to a cluster stayed `active` after its harness ended, holding its Pod
  and an admission slot until someone stopped it.

Constraints: the Kubernetes stop's order (fence, seal, capture, record,
release) and its fencing and sealing stay as they are; no new registration
transition; no stored-format change; a newer home must work with an older
executor, and an older home with a newer one. Rule 7 adds one optional field
to the workspace archive; see its compatibility paragraph.

## Decision

### 1. One rule decides what a stopped visit keeps

`session.StopKeeps` decides, for both placements, from five facts the
placement holds once the writer is fenced: first or resumed visit, turnless,
whether the harness exited, whether its state proves completion
(`harness.ProvesCompletion`) and whether the visit has a conversation. It
returns what the stop keeps and, when it captures, what it keeps if the
stopped state is refused. `session.FallsBack` decides which capture failures
that applies to (rule 2).

| Inputs | Kept | Stopped state refused | Any other capture failure |
| --- | --- | --- | --- |
| Not exited, not turnless | Captured checkpoint | What it started from | The stop fails |
| Turnless (a first visit) | What it started from | No capture | No capture |
| Exited, state proves completion, with a conversation | Captured checkpoint | What it started from | The stop fails |
| Exited, state does not prove completion | What it started from | No capture | No capture |
| Exited, no conversation | What it started from | No capture | No capture |

Since 2026-12-19 the rows of a turnless and of an exited visit, and what a refused
state keeps, hold for tasks only. An interactive session's files and open
conversation, if any, are saved however its agent ended. If the conversation is refused, its files are still saved,
and its exit records what could not be (`exit.lost`)
([ADR 0101](0101-a-deadline-saves-the-work-as-it-was.md)).

Corrected 2026-12-19: a refused state first failed a graceful stop. The agent
had quit by then, so every repeat was refused too and only `cancel`, which
discards the session, ended it. Such a stop now ends, as after an exit. It has no exit of the harness's own, so it gets one with
code 1, `exit.lost` and no cause (`Exit.CouldNotSave`), which older clients show
as a failure rather than as work that was kept.

### 1a. The work is checked before the agent is ended

Removed 2026-12-21: the helper has no `check-stopped` command, and the fenced stop no longer waits on a check before the agent is ended (`harness.NativeCheckWait` is gone); the stop's bound no longer includes the 30-second check. A person's `stop` or `move` is still forecast before it begins: if the checkpoint would lack something, such as an unfinished merge, a file that can't be saved or is too large for the room, or Git's history when there is no room for it, the command names it and does not begin unless `--anyway` is given ([session commands](../reference/session-commands.md)). A stop that begins saves what fits and lists what it left out ([ADR 0103](0103-a-saved-session-holds-every-chat.md)). The text below is kept as the record of what 0.3.x did.

A graceful stop can do better than report a loss. Once the turn has ended, and
before it asks the agent to quit, the placement runs the helper's
`check-stopped`. That is the capture's own code under the same
`maxCheckpointBytes`, and says one of:

| Answer | Meaning | The stop |
| --- | --- | --- |
| `saves` | A capture would save it. | Goes on. |
| `over_limit` | Only a higher limit, up to 64 MiB, would save it. | Waits, with the agent running, and says which setting to raise. The next stop under the higher limit saves the work. |
| `no_room` | The capture would have no room for its copy of Git's objects. | Waits, with the agent running, and says where to delete files. The next stop saves the work. |
| `too_large` | No limit a person can set would save it. | Goes on, and reports the loss. |
| `damaged` | The conversation does not validate. | Goes on, and reports the loss. |

The sandbox controls what is checked, so the check never holds a stop by itself:
after 30 seconds (`harness.NativeCheckWait`), on any failure, and with an older
helper, the stop goes on without it. A task has nobody to raise a limit, and a
deadline holds nothing, so neither waits. The answer is a forecast; the capture
of the fenced state decides.

A capture copies Git's objects to the helper's own 16 MiB `/tmp`, or, when they
don't fit there, to the session's volume, where the agent is gone by then. Before
2026-12-19 it used only `/tmp`, so a history over 16 MiB failed every capture.
The check chooses with the same code (`workspace.ScratchFor`), so it knows before
the agent ends that neither has room. A capture that still finds no room, because
something filled it since, is refused: the session ends and reports the loss. No
later try could end otherwise, because nothing writes any more.

The check runs beside the agent, which could change a copy on the volume. So when
the capture would use the volume, the check copies nothing and adds up the
objects' sizes. That can count objects that a capture leaves out, so it can ask
for a higher limit that the work didn't need.

For the hold to have a way out, the Docker placement opens with a higher
`maxCheckpointBytes`, or another `retainedBytes`, while visits made under the
earlier ones exist: no container was made with either. Every other setting stays
bound to them. So does a checkpoint limit below the last one in effect, because a
checkpoint made under that one could not be read; the placement records it in
`storage-limits` beside its `config.json`. For `no_room` the way out is the
person's own access to the agent's container, as the terminal's input is paused.
Work whose conversation and working files alone are over the highest limit is
`too_large` even when there is no room either: deleting files for Git's copy would
not save it.

Work is dropped only on proof that it can't be saved (2026-12-20). The helper keeps
one notes file in its private directory, `/tmp/sproozi-checkpoint/notes`, with a line
per part of the save that is running (`runs`), that failed (`failed`) or that ran out
of time (`slow`), and per file it couldn't read (`unread`). The parts are the open
chat, the workspace and the other chats. A try that the stop itself ends (SIGTERM, a
service restart, a later capture taking over) notes nothing; a part whose `runs`
line is left behind was killed, as when memory runs out, and counts as failed. Git
killed by a signal is the failure of the workspace part, never an answer from Git.
After a failed try the helper exits 75 and the same stop captures again. A part
that failed twice is given up one step at a time, the smallest loss first: the
workspace's Git history, then its files; the other chats, then all but the open one;
the open chat last, which starts a new chat. All tries of one stop share one budget,
`checkpoint.StopBudget`, 10 minutes on Docker and Kubernetes alike (the executor's
settle bound is two minutes longer). Each try has at most 4 minutes and three fifths
of what is left; one with less than 4 minutes is hurried, and a part that runs out of
time in it is left out at once, its reason saying that time was the reason. So a stop
saves what it can by the end of its budget, as at a deadline, and the person's
`status` says which try it is on. A try that ran out of time while it waited for
whoever reads its output, more than half of its time, counts against no part. What
fails the same way on every try, such as a sparse index, the reserved reference
`refs/sproozi-checkpoint/index` or more untracked files than Git can list, is left
out on the first, with that reason. When room is short, the history goes first, then
the other chats, then the files and the open chat: the workspace is measured with
room kept for the chats. One plan decides this once, from every candidate's size: the
open chat is given room only if it fits at all, the largest files are left out only for
the open chat or the rest of the files, and the history goes only when the files need
its room or when that lets one more of the other chats in, counted in the order they
are saved, each while it fits. Nothing is given room that the plan leaves out, so a chat
that fits either way, or never, costs the files and the history nothing. The chats part
then chooses by the same rule; a chat that continues another needs that one too, which
the plan doesn't count. On a cluster the stop's request has no way
to report progress, so `stop --cluster` says at once that saving can take up to about
10 minutes; a channel for progress was not added for this. After 10 failed tries, or 20 in all, the state counts as
refused. Once the budget is spent, tries go on only while each can step down once
more, six at most, and the stop then fails with the last try's reason and can be
repeated; its notes carry on. This replaces a helper killed twice counting as refused, the separate files
`parts` and `skipped.json`, and errors judged by their text.

A save leaves the session's volume as it found it: the helper runs as the agent's
user, who owns the files, and opens a file or folder closed to that user only while
it reads it, then gives back its mode, with setuid, setgid and sticky. A helper that
is killed while a folder is open leaves it open to its owner; nothing is lost by that. The alternative, a capability that reads past
modes (CAP_DAC_READ_SEARCH), would give the helper rights that the agent's own user
lacks.

Git's history is saved with the differences between versions that Git stores, unless
one of them, or what it is a difference from, is over 2 MiB: then the pack holds those
whole, as a restore would need both whole in memory. A save that is accepted can
then be restored in the helper's memory. Checking each pack by restoring it during the
save was the other choice; it costs about as long again as the restore, every stop.

A stop that fails is retried and captures again. "What it started from" is
the checkpoint a resumed visit started from, or, for a first visit, no
checkpoint, so the session keeps its starting workspace. The Docker placement
records either as no checkpoint, and the session keeps the one it had. The
Kubernetes placement writes a resumed visit's input as its output, as its
registry receipt needs, and a first visit's receipt names no checkpoint.

Both placements call the function. When Docker captures does not change: a
test over every record shape compares it with the expression it replaced.
Which failures fall back does change (rule 2). The two defects are rows of
the table: an exited visit whose stopped state is refused, such as a Codex
turn left unfinished, keeps what it started from, and a stopped Claude Code
container is never captured.

### 2. Only a refused stopped state falls back

The first version of ADR 0062 fell back on any capture failure of an
exited harness, as Docker did. Review found that this discards a
conversation a retry could keep: a capture cut off by the stop's bound or an
abort, or a helper or exec failure, kept what the visit started from, and on
Kubernetes a resumed visit retained its input before its receipt, so every
retry kept it.

A stop now falls back only when the capture's failure is
`session.ErrUncapturable` and the stop's context has not ended. The writer is
fenced, so a refusal of its state is the same on every capture, and a retry
would decide the same. That is why the Kubernetes placement may retain a
resumed visit's fallback before its receipt is recorded. Both placements
return `session.ErrUncapturable` in two cases:

- **The helper refused the stopped state.** `capture-stopped` now says why it
  failed, with exit codes defined once in `internal/checkpoint` (`exit_codes.go`)
  and imported by the helper and both placements:

  | Code | Name | Meaning |
  | --- | --- | --- |
  | 0 | | The checkpoint is on standard output. |
  | 65 | `ExitStateRefused` (sysexits `EX_DATAERR`) | The fenced state does not make a checkpoint: no completed turn, as when the harness left its turn unfinished; another conversation; a failed continuity check; a state over the checkpoint bound; a conversation file that is absent, not a plain file or unreadable because of its own permissions; a native directory that fails the safety checks. The harness capture functions mark these with `harness.ErrStateRefused`. |
  | 74 | `ExitCaptureFailed` (sysexits `EX_IOERR`) | The capture could not be carried out: an I/O error from the volume or the output, anything environmental. Repeating it may succeed. |
  | 75 | `ExitTryAgain` (sysexits `EX_TEMPFAIL`) | A part of the save failed and is noted: the next capture repeats it, or leaves out what has failed twice, as described in rule 1a. |
  | 1 | | Every failure of a helper older than the codes, and every failure of the helper's other commands. |

  The codes differ from 1, from a shell's 126 and 127, and from a signal's
  128+n. `checkpoint.HelperExitCode` reads the code from a Docker exec
  (`ExitCode`) or a Kubernetes exec (`ExitStatus`).
- **The bytes the helper returned do not validate** in the placement's own
  checks: `checkpoint.Inspect`, their harness and thread, and
  `checkpoint.ValidateContinuity`.

How each placement reads a failed capture:

| Helper result or error | Docker | Kubernetes |
| --- | --- | --- |
| 65, state refused | Falls back | Falls back |
| The placement's own checks of the returned bytes fail | Falls back | Falls back |
| 74, could not be carried out | Stop fails; retry captures | Stop fails; retry captures |
| 75, try again; 137, killed | The same stop captures again (`checkpoint.Helper.Capture`) | The same stop captures again |
| Any other code or signal, or an exec the stop ended (-1) | Stop fails | Stop fails |
| Exec, Docker or transport error with no exit code | Stop fails | Stop fails |
| 1 without the helper's failure line: the docker CLI's own failure, such as a daemon it cannot reach | Stop fails | Stop fails |
| The stop's context ended (its bound, an abort) | Stop fails | Stop fails |
| A failed write of the kept checkpoint | Stop fails | Stop fails |
| 1 with the helper's failure line | Stop fails; retry captures | Stop fails; retry captures |
| No answer to `version` before the first try, the release's helper since 0.4.0 | Earlier helper: `capture-stopped`, inside the budget | Earlier helper: `capture-stopped`, inside the budget |

"Falls back" applies only to an exited harness whose stop would otherwise
capture (rule 1); a graceful stop fails on every capture failure.

Code 1 cannot be told apart, and the helper's image can be older than the
service or executor that runs it: a local installation keeps its sandbox
image across CLI upgrades, and a cluster's runtime image is the operator's.
How a try ended once decided that a helper was an older one, and a try that a
slow reader of its output cut short was then taken for one, and ran the old
command with no bound. Since 0.4.0 each stop asks the helper `version` before
its first try instead. Every helper since 0.4.0 answers it with the format it
writes, and every earlier one refuses it as it refuses any command it doesn't know:
code 1, with its failure line `Checkpoint operation failed:`
(`checkpoint.HelperFailurePrefix`) on Docker, where the docker CLI also exits 1 for
its own failures. Only that answer makes the helper an older one; any other end of
the question, such as a call cut short, fails the stop, which can be repeated. Code 1
from a try is then a failure like any other. Every call to the helper is bound: a
try by its `--timeout` and 30 seconds more, the question by 30 seconds, and an older
helper's capture by what is left of the 10-minute budget. A docker client that is
held, as one stopped by a signal is, is killed at its bound and its streams closed
5 seconds later.

### 3. A lost quiesce reply is a graceful stop

A home-requested stop of a Codex visit could finish its handoff, end the
native container and lose its reply. Kubernetes then never recorded the visit
as quiet, and its retry recorded an exit from the container's code. Docker
treats the same event as graceful: when the state proves completion and the
agent container is seen to stop within about ten seconds, the stop goes on
with no exit.

The Kubernetes stop now does the same. After an unacknowledged quiesce of a
harness whose state proves completion, it waits up to ten seconds
(`lostReplyWait`) for the native container to end. Then, and on any retry
that finds the container ended, it treats the ending as this placement's own
graceful stop when the supervisor exited 0 and its last output lines (the
last 50 within 64 KiB, through `pods/log`) hold no exit report. The
supervisor writes a report for every other ending (ADR 0038). This needs no
new stored field: the evidence is the supervisor's own ending. Nothing that
marks the quiesce as sent is recorded, and the registration stays `active`
until the stop is quiet. Output that cannot be read, a nonzero code, or any
report, is an exit, as before.

The last lines are enough. The report is the last line the supervisor writes
before it exits, and the harness's terminal output never reaches the
container's log: it goes to the supervisor's terminal, which keeps it for the
report's `output` field. If a report were still missed, a Codex visit that
exited by itself with code 0 would be classed as a graceful stop, and that is
saved. A completed turn is then captured, which its state allows; an
unfinished one is refused, and since a graceful stop does not fall back, the
stop fails on every retry until it is cancelled. A Claude Code ending is
never classed as graceful.

The Docker placement makes the same decision on a retry. Before, it decided
only in the call that lost the reply, so a retry after that call ended first
recorded an exit for a graceful stop. A stop that finds the agent container
already stopped is now graceful under the same conditions: the state proves
completion, the supervisor exited 0, and its last 50 output lines, read
through `docker logs`, hold no exit report.

A Claude Code container never proves its turn (ADR 0011). A lost reply there
is an exit, on both placements.

### 4. The discard is logged

When a stop falls back, both placements log `Discarded the captured state of
stopped visit ALLOCATION of execution EXECUTION and kept the checkpoint (or
workspace) it started from: ERROR`. The Docker placement writes this to the
service's log and the Kubernetes placement to the executor's standard error.
The stopped visit cannot carry the fact to the user without a new field:
`session.Exit` holds the harness's code, cause, deadline and its own
terminal output, and `status` prints only those. It would need a field on
`session.Exit`, or on the stopped visit, such as `kept: "start"` with the
reason, carried on the wire and in the journal and the catalogue, and printed
by `status`. Older homes' strict decoders refuse an unknown field, so it would
need the same compatibility handling as rule 6.

Such fields exist since 2026-12-19, as `exit.lost`. A client names the later
fields it knows in the `Sproozi-Known-Fields` header, and the executor leaves the
others out of its answers (`profile.ForClient`, whose `laterFields` lists them).
So one session with such a field doesn't cost an older client its whole session
list. The older client then doesn't hear that work was lost; it still sees an
exit with code 1.

### 5. A first visit that bound a conversation may keep no checkpoint

The Kubernetes registry accepted a stop receipt without a checkpoint only for
a first visit with no native UUID bound. A first Claude Code visit that bound
its conversation and then exited must now keep no checkpoint, so the receipt
rule is now: a resumed visit's receipt always names a checkpoint; a first
visit's may name none, whether or not it bound a native UUID; a first visit
with none bound never names one. The phase transition (`complete-stop`, from
stopping to stopped) is unchanged, and so are the fields. The placement
reports the bound thread with the stop, with the exit, as Docker does, and the
coordinator keeps the session's own thread and workspace because the stop has
an exit and no checkpoint. The registry's recorded-outcomes table holds the
new state and its replay conflicts.

### 6. An `exited` placement action

The placement protocol gains `exited`, carrying the launch and incarnation.
It is authorized, validated and never `expired`, like the other placement
actions, and is bounded by the connection's short timeout, since it reads one
Pod. The executor answers it from the Kubernetes placement's `Exited`,
`{"exited":true}` or no field; an executor whose placement cannot observe
exits answers `unsupported`. `Exited` only tries the visit's lock: a visit
another operation holds, such as a stop in progress, is being acted on and
reports no exit, so no request waits behind a stop. The protocol client and
home's remote client implement `session.ExitObserver`, so home's watcher
stops such a visit through the coordinator, which ends with what rule 1
keeps.

Home's watcher asks each session's placement in its own goroutine, at most
one check per session at a time, and bounds each question to ten seconds, so
an unreachable executor delays no other session's check. A failing check is
logged once each time its reason changes, and once when checks succeed again.

Compatibility. A home of ADR 0062's release reads an older executor's `404
invalid_request`, or `unsupported`, as no exit, as it saw before, without an
error, and its connection stops asking; a new connection, made after a failure
or before its token expires, asks again, so an updated executor is noticed.
An older home never sends the action, and no other answer carries the field.

### 7. A stop's capture leaves out the entries it refuses

The checkpoint helper's `capture-stopped` captures the workspace with
`workspace.CaptureStopped`. Where `workspace.Capture` fails on a working-tree
entry it refuses for the entry's own content, `CaptureStopped` leaves the
entry out, stores everything else, and records what it left out in the
archive's manifest. The capture succeeds, the helper exits 0, and the stop
keeps a new checkpoint as any graceful stop does. Only the entries left out
are lost; the session stays resumable.

An entry is left out, with its reason, when it is:

| Entry | Reason recorded |
| --- | --- |
| A symbolic link, including a tracked file the agent replaced with one, whether its target is inside the workspace or not | `a symbolic link` |
| Any path below a symbolic link | `below a symbolic link` |
| An untracked nested repository, listed by Git as `DIR/` | `a nested Git repository` |
| A tracked file below a directory the agent made a repository of its own | `inside a nested Git repository` |
| A file or directory with setuid, setgid or sticky permissions | `setuid, setgid or sticky permissions` |
| An entry on another filesystem, or a Windows reparse point | `on another filesystem or a reparse point` |
| A tracked file the agent replaced with a pipe, socket or device; Git does not list untracked ones | `not a regular file` |
| An untracked name restore refuses: a control character, a Windows device name or short-name alias, a trailing dot or space, `.gitmodules` | `a name a checkpoint cannot restore on every platform` |
| An untracked name that differs only in case from a tracked one, or from another untracked name kept before it | `a name that differs only in case from another path` |
| An `--include-ignored` file that is no longer an ignored regular file. One that is no longer ignored is kept as any untracked file, and not listed. | `a selected ignored file that is no longer an ignored regular file` |

Safety does not change: each of these is refused by the same check as
before, and only the consequence differs. Nothing refused is read; a link is
never followed, so a link out of the workspace stores nothing of its target.
Restore needs no change, because the archive holds only entries it already
accepts. A left-out tracked file keeps its index entry and its history and is
missing from the restored working tree, which Git shows as a deletion. A
left-out nested repository is absent from the restored workspace: neither its
working files nor its `.git` directory are stored.

Everything else still fails the stop as before:

- Whole-capture failures: the root is not a real directory or is not an
  ordinary Git repository; Git fails; a file cannot be read (an I/O or
  permission error); the store cannot be written.
- Limits on the whole checkpoint: `--max-bytes` (exit 65, rule 2), more than
  10,000 selected entries or Git metadata entries (exit 74).
- Git's history and index: a commit or index entry that is a symbolic link,
  a gitlink or another mode, a path restore refuses in a tree, a conflicted,
  sparse or split index, a shallow or partial repository. Leaving these out
  would mean rewriting the index or history, which capture does not do.

`run`, and a remote run's upload, keep `workspace.Capture`, which still fails
on every such entry, so a user's own repository is refused before anything
starts and can be fixed. Its errors now name the entry and the reason, such as
`workspace: "vendor-src" is unsupported: a nested Git repository`.

**The list is bounded and untrusted.** The manifest records `omitted`: the
`count` of entries left out, at most 10,000, and `listed`, the first 20 by
path. A listed path is cut to 200 bytes, ending `...`, and a run of invalid
UTF-8 becomes `?`. Restore checks those bounds before it uses the archive, and
reads the list only as text. `checkpoint.Omitted` and `workspace.Omitted` read
it.

**The user sees it.** The local service's session status carries it as
`omitted`, read from the session's committed checkpoint. `stop`, `status` and
`resume` print it under `Left out`, with each path quoted
(`strconv.Quote`) and each reason with nonprintable characters replaced, then
`and N more` for entries past the list. It stays with the checkpoint, so a
pulled session's local `status` shows it, until a later stop replaces the
checkpoint. A remote executor's own sessions do not show it in the remote
`stop` or `status` output yet (tradeoffs).

**Compatibility.** The field is omitted when nothing was left out, so such a
checkpoint is the same as before. A release before this one refuses an
archive that carries it (strict decoding). Under an older service or
executor, a helper image of this release returns a checkpoint the placement's
own checks refuse (rule 2): a graceful stop fails as before, and an exited
visit keeps what it started from. An older home cannot pull such a
checkpoint, and a rollback cannot resume a session whose checkpoint carries
it. A helper image older than this release fails the stop as before.

## Alternatives

- **Two rules with an agreement test.** Keep Docker's `needsCapture` and a
  Kubernetes switch, and run one table against both. It catches a
  disagreement only for rows someone wrote; one function cannot disagree.
  The function needs no backend: it lives in `internal/session`, beside the
  coordinator that reads its outcome.
- **Fail the stop after an exited capture fails, as Kubernetes did.** It never
  loses a conversation, but a capture that cannot succeed leaves a stop that
  never finishes, which ADR 0060's principle forbids. It is what Kubernetes
  still does for a helper older than the result codes.
- **Fall back on any capture failure of an exited harness, as Docker did and
  ADR 0062 first decided.** Every exited stop finishes, but a capture cut
  off by the stop's bound or an abort, or a helper or exec failure, drops a
  conversation that a retry would keep, and nothing says so.
- **Treat any failed helper command as a state refusal.** A helper crash, its
  timeout, an exec failure and a full volume look the same, so it is the
  previous alternative again. The result codes tell them apart.
- **Report the reason on the helper's standard error.** The Kubernetes
  placement discards the helper's text, Docker keeps 4 KiB of it inside an
  error, and matching text is fragile; an exit code is part of every exec's
  result.
- **Treat code 1 the same on both placements.** One rule would be simpler, but
  either choice makes one placement worse than before against an older image:
  falling back would let Kubernetes drop a conversation an environmental
  failure hid, and failing would leave Docker's exited stops unable to finish.
- **Record that the quiesce was sent.** A local flag saved before the quiesce
  would mark a lost reply directly, but it is a new stored field, and the
  supervisor's own ending already shows a graceful stop.
- **Capture a bound Claude Code conversation from a stopped container.** It
  keeps more, but the transcript may end mid-turn, and ADR 0011 refuses to
  claim a turn that nothing proved complete.
- **Record the exit in the registration.** The registry could then accept a
  receipt with no checkpoint only for an exited first visit. That changes the
  stored format, which older executors refuse; the receipt rule is narrower
  in effect, since only a first visit is affected and its workspace is the
  execution's state either way.
- **Have the executor's own exit sweep stop home-owned visits.** The executor
  does not own them: home's coordinator does
  ([ADR 0018](0018-coordinator-owns-every-visit.md)), and a stop the executor
  made by itself would leave home's journal `active` until its next stop.
- **Fold the exit into `inspect`.** An active observation would carry a new
  state or field that an older home's strict decoder refuses.

For rule 7:

- **Keep failing the stop (ADR 0062).** It never loses a byte, but an
  ordinary agent action leaves a stop that only `cancel` ends, which loses
  the whole visit.
- **Classify a refused entry as a refused state (exit 65).** An exited Codex
  visit would then keep what it started from, but a graceful stop still fails
  for ever, and the visit's whole conversation is discarded for one entry.
- **Add `sproozi stop ID --keep-start`** (ADR 0062's revisit). It ends any
  stuck stop, but keeps nothing of the visit and needs the user to find it;
  rule 7 keeps everything but the entries without asking. It is still the
  answer for the failures rule 7 leaves (revisit conditions).
- **Store a nested repository's working files without its `.git`.** Restore
  would accept them, and they would appear as untracked files of the outer
  repository: the nested repository's history, branches, index and uncommitted
  state would be lost, and a Git command run inside the directory would then
  act on the outer repository, where the agent's next `git add -A` would stage
  them. Choosing which of its files to keep would also need its own ignore
  rules, which capture would have to read without running Git in a repository
  it does not trust, and its build outputs would count against the byte
  limit. Leaving the whole directory out loses less that matters: the agent
  can clone it again.
- **Store a symbolic link, as a link or as its target's content.** The archive
  holds only regular files and restore refuses anything else in the workspace
  it publishes (ADR 0008); a link restored into a sandbox can point anywhere
  the next visit's process can read. Storing the target's content follows the
  link, out of the workspace for a hostile one.
- **Warn on the helper's standard error.** Neither placement shows the
  helper's text to the user on success, and it would be gone by the next
  `status`; the manifest travels with the checkpoint.
- **Add the list to `checkpoint.Metadata`.** It would reach every view that
  carries `checkpointInfo`, but the metadata is compared as a value and
  stored in journals, receipts and the remote registry, which strict decoders
  read; a separate reader of the checkpoint changes none of them.

## Tradeoffs and consequences

- A stop now keeps a checkpoint that lacks what it left out. The user is told
  once by `stop` and again by each `status`, but nothing asks them to agree:
  a link the agent made is lost without their choice, where before the stop
  failed and they could remove or replace it before stopping again. An agent
  that made a link, or cloned a repository it needed, finds it missing on
  `resume` and must recreate it.
- A left-out tracked file looks deleted after `resume`. Its content is still
  in the index and history, unless the index entry was itself the agent's
  change.
- `run` refuses what a stop leaves out. A workspace the user brings is theirs
  to fix before anything starts; a workspace the agent changed is not.

- A fallback, once taken, is kept: an exited visit whose stopped state is
  refused keeps what it started from, and a retry does not capture again. The
  state is fenced, so a capture would be refused the same way. The user sees
  only the exit; the log names the discard.
- Before ADR 0062, Docker kept what an exited visit started from on any
  capture failure. With a helper of ADR 0062's release it now fails the stop, and
  its retry captures, for: code 74; a failed verification of the helper
  container; a helper container that is not running; the docker CLI's own
  failure, code 1 without the helper's line; codes 126 and 127; a killed
  helper (137, or -1 when the stop's context killed the exec); an ended
  context; and a failed retain of the captured checkpoint.
- Against a helper image older than the result codes, nothing improves:
  Docker keeps what an exited visit started from for any helper failure, as
  before, and Kubernetes fails the stop of an exited visit whose state the
  helper refused on every retry, as before, until the image is updated; the
  session can be cancelled.
- What the helper classifies as refused is a list: the conversation file's
  own checks; a conversation file that is absent, not a plain file, or
  unreadable because of its own permissions or type; a native directory that
  fails the safety checks; a state over the bound; and a failed continuity
  check. One read error can be either, so its kind decides: not found,
  permission, not a directory and a link loop are the state; an I/O error
  from the volume is the environment. A working-tree entry the workspace
  capture refuses is left out (rule 7); anything else Git or the workspace
  capture refuses, other than its size, is reported as could not be carried
  out, so it fails the stop rather than risk discarding a conversation.
- A lost-reply stop is told from an exit by the supervisor's ending. If the
  supervisor's output cannot be read, as when `pods/log` is denied, the ending
  counts as an exit, as before.
- A first Claude Code visit that exited after its stop bound a conversation
  keeps none, and its next visit starts again from the workspace. A Claude
  Code stop whose reply was lost keeps only what the visit started from.
- Rolling back after ADR 0062's release stopped a first visit that way meets a
  registration whose receipt names a native UUID and no checkpoint, which an
  older release refuses to read. An older executor reports that visit's stop
  as failing. An older controller marks its run `Failed` with reason
  `SessionBindingRejected` instead of ending it as stopped. An older gateway
  fails closed for it, which denies nothing that should run, since the visit
  has stopped. Only such a visit is affected, and only until the components
  are updated again. Registrations the older release wrote all still load.
- Home asks each executor about each of its active sessions every five
  seconds, through the port-forward. A check against an unreachable executor
  holds that executor's client while it tries to connect, so a user's own
  stop or attach to that executor can wait up to the ten-second bound behind
  it. Other executors and Docker are not delayed.
- Home moves only resumed visits to a cluster, so home's watcher never meets a
  first visit there; first visits on a cluster belong to the executor's own
  owner, whose sweep already used the placement's `Exited`.
- Some capture failures are still permanent, although rule 7 removes the
  commonest: a workspace too large for the helper container's memory, so the
  helper is killed (137) on every attempt; a workspace Git cannot bundle, or
  one whose index or history holds what capture refuses, such as a link or a
  nested repository the agent staged with `git add`, a conflicted merge, or a
  file the agent made unreadable, which the helper reports as 74; and a
  graceful stop whose checkpoint is over `--max-bytes` (65, which only an
  exited visit falls back from). The stop of such a visit fails on every
  retry. The user sees
  the session `stopping`, at home as on an executor, with the stop's failure
  each time they run `stop` or `recover`: a save that fails after the agent is
  stopped leaves nothing unknown (`session.ErrSaveFailed`). The only command that
  ends it is `cancel`, which keeps no checkpoint from the visit and leaves the
  session cancelled, so it cannot be resumed, although the checkpoint the
  visit started from is still good. ADR 0060 says no state may have only an
  exit that destroys the session; this one still does (revisit conditions).

## Revisit when

- The owner decides how to end a stop that cannot capture, so that a session
  whose capture fails for ever keeps what the visit started from instead of
  being cancelled. The smallest decision: a stop option, such as
  `sproozi stop ID --keep-start`, that the session's owner may give (the home
  user for a home session, the executor's home principal for a remote one,
  through the existing stop action with one more request field), only for a
  visit whose writer is already fenced and whose usage is sealed. It records
  the choice in the execution's journal and the placement's record before it
  acts, finishes the stop with what the visit started from, logs it as a
  discard naming who asked, and shows it in `status`. It needs the owner to
  decide who may ask, whether a graceful stop may use it, and the wire and
  stored field. Rule 7 ends the stops that a working-tree entry failed; this
  remains for the failures listed in the tradeoffs.
- A remote executor's own sessions need the left-out list in the remote
  `stop` and `status` output. The remote view (`work.View`) needs a field for
  it, which an older CLI's strict decoder refuses, so it needs the same
  compatibility handling as rule 6. Until then a pull shows it locally.
- Agents often stage what rule 7 leaves out (`git add -A` after a clone makes
  a gitlink): capture could then drop such index entries from its private
  copy of the index and list them, as it does for working-tree entries.
- A user needs to keep what rule 7 leaves out: a nested repository could
  travel as its own bundle, or a link inside the workspace as a link that
  restore checks.

- Images older than the capture helper's result codes are no longer
  supported: the legacy mapping of code 1 goes, and code 1 then fails the
  stop on both placements.
- A user needs to see a discard in `status`: `session.Exit` or the stopped
  visit then needs a field for it (rule 4).
- A harness's state can prove a completed turn of a stopped Claude Code
  container: the "state does not prove completion" row goes away for it.
- Registrations gain a version that can carry an exit, which would let the
  receipt rule name it.
- The protocol gains a push channel from executor to home, which would replace
  polling `exited`.

## Links

- Implementation: [shared rule](../../internal/session/kept.go),
  [helper result codes](../../internal/checkpoint/exit_codes.go),
  [refused states](../../internal/harness/state_refused.go),
  [checkpoint helper](../../cmd/checkpoint/main.go),
  [Kubernetes stop](../../internal/runtime/kubernetes/placement/lifecycle.go),
  [registry receipt](../../internal/runtime/kubernetes/registry/registry.go),
  [Docker stop](../../internal/runtime/docker/transitions.go),
  [protocol client](../../internal/session/profile/client.go),
  [protocol server](../../internal/session/profile/server.go),
  [remote client](../../internal/session/remote/client.go),
  [exit watcher](../../internal/session/home/exits.go),
  [left-out entries](../../internal/workspace/omitted.go),
  [workspace capture](../../internal/workspace/workspace.go),
  [checkpoint capture](../../internal/checkpoint/archive.go),
  [session output](../../cmd/sproozi/output.go)
- Tests: `internal/session/kept_test.go`, `internal/runtime/docker/kept_test.go`,
  `internal/checkpoint/capture_test.go`,
  `internal/workspace/omitted_unix_test.go`,
  `internal/session/home/omitted_test.go`,
  `cmd/sproozi/omitted_test.go`,
  `internal/runtime/docker/helper_result_test.go`,
  `internal/runtime/kubernetes/placement/helper_result_test.go`,
  `internal/runtime/kubernetes/placement/exited_test.go`,
  `internal/runtime/kubernetes/placement/coordinator_test.go`,
  `internal/runtime/kubernetes/placement/remote_exited_test.go`,
  `internal/runtime/kubernetes/registry/initial_test.go`,
  `internal/runtime/kubernetes/registry/outcomes_test.go`,
  `internal/session/profile/exited_test.go`,
  `internal/session/home/exits_test.go`,
  `internal/session/home/exits_remote_test.go`
- References: [what a stopped visit keeps](../reference/native-control.md#what-a-stopped-visit-keeps),
  [noticing an exit](../reference/cluster-executors.md#noticing-an-exit),
  [session commands](../reference/session-commands.md)
- Related: [ADR 0008](0008-selected-native-and-git-checkpoints.md),
  [ADR 0011](0011-native-session-compatibility-and-completion.md),
  [ADR 0013](0013-configured-projects-and-workspace-revisions.md),
  [ADR 0032](0032-stopping-a-visit-with-no-native-conversation.md),
  [ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md),
  [ADR 0038](0038-exited-agents-and-one-recovery-path.md),
  [ADR 0060](0060-no-state-waits-on-a-deadline-to-end.md),
  [ADR 0061](0061-a-stop-survives-an-interrupted-write.md)
