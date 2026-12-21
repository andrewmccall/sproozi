# 0103: A saved session holds every chat its agent wrote

Status: accepted
Date: 2026-12-21

Replaces the part of [ADR 0008](0008-selected-native-and-git-checkpoints.md) that
selects one exact conversation file, and its format. Amends
[ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md) on what a save leaves
out, [ADR 0072](0072-the-managed-harness-contract.md) with a new required fact,
[ADR 0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md) on the
conversation a stop keeps, and [ADR 0101](0101-a-deadline-saves-the-work-as-it-was.md)
on a conversation that can't be read.

## Problem and constraints

A session can have many chats. `/new` and `/clear` begin one, a fork begins one,
going back in Codex begins one, and so does a chat begun from the phone. Before
0.4.0 a saved session held one conversation: the one the person had open at the
stop. Every other chat of the visit was lost without a word, though a person uses
`/clear` and `/new` as an ordinary part of their work.

The format grew from saving a task, which has exactly one conversation. It parsed
that conversation on the host, rebuilt it on restore, held the whole checkpoint as
base64 in JSON, and refused a conversation it could not parse, which took the
files with it or held the stop.

The constraints: the same behaviour for Codex, Claude Code and Copilot; nothing
left out silently; no authority carried from one sandbox into the next; a session
saved by v0.3.2 still resumes.

## Decision

1. **The agent's chat files, as files.** A saved session is a tar stream
   compressed with zstd (8 MiB window). Its first entry, `sproozi.json`, is format
   version 3: the agent, the chat to open, its last turn and whether that turn was
   cut, a task's final text, the totals, and what was left out with the reason.
   The workspace follows, unchanged in meaning, then every chat file under its
   path in the agent's home, the chat to open first. Each client finds its other
   chats in its own list (`/resume`) after a resume, each with its own history.
2. **A pattern list per harness, and nothing else of the home.** `Chats` is a
   required registry fact (ADR 0072): the roots and path patterns of a harness's
   chat files and the files that belong with them (names, tool output, pictures,
   Copilot's `workspace.yaml`). No pattern names settings, hooks, skills, MCP
   servers, memory, sign-in files or databases, and a test puts a marked sign-in
   wherever a client keeps one and searches the archive for it.
3. **The host parses no chat.** It checks paths, types, counts and sizes, counted
   while reading, and trusts only the first entry, which Sproozi's own checkpoint
   helper writes once the agent has stopped. Restore writes regular files only,
   through `os.Root`, mode 0600, and follows no link.
4. **The chat to open** is the one the supervisor reports as open, as ADR 0099
   chooses it. One that even its owner can't read, or that is damaged, is kept as
   it is and named: the stop goes on once the file is still, and a resume opens a
   new chat and says which one could not be opened. A chat closed to the agent's
   own user is read by that user and its mode given back.
5. **A damaged or cut chat costs no other chat anything.** Capture cuts every
   chat file after its last newline, so the client can append its next row. A
   damaged chat is saved as it is. A link or special file among a client's chats
   is left out and named. The supervisor records the chat files' lengths at a
   launch, so a turn that arrived cut in another chat never holds a stop.
6. **What does not fit is left out and named.** Two budgets. What a save holds
   is at most the session's volume, which a restore fills: `local.volumeBytes` on
   Docker, the AgentRuntime's workspace `sizeLimit` on Kubernetes. Its file is at
   most the placement's `maxCheckpointBytes`, as a save is held whole in memory
   on its way between helper, placement and store. One room plan keeps, in order,
   the open chat, the working files, the other chats by last use, and Git's
   history, which goes only when that lets another chat in; a Codex chat takes the
   files it was forked from with it. The packed size is only known once written:
   a first pass counts it, and passes for less room leave out more in the plan's
   order until the file fits. The file is then written from the same prepared
   workspace and must be the size counted, or the try fails and is repeated; it
   never passes the bound. `stop`, `status` and `resume` name each file left
   out, under "Not saved", with its chat and the reason, which names
   `maxCheckpointBytes` when the file's bound left it out; `--json` has the same.
   On Docker a resume refuses, before it makes anything, a save that holds more
   than the volume; on Kubernetes the executor refuses it once the Pod exists,
   before the helper restores anything, naming both sizes and
   `ephemeralWorkspace.sizeLimit`. A Docker helper has the volume and 256 MiB of memory, as a restore's
   files in the volume's memory count as the helper's (the
   [local installation reference](../reference/local-installation.md) and the
   [cluster executor reference](../reference/cluster-executors.md) give the
   values).
7. **Every end saves what it can.** A stop, a deadline, a quit or a crash goes
   through one capture with one time budget, retries a part that failed, and saves
   the rest; what it can't save it names (ADR 0101). A checkpoint helper killed
   alone on Docker is replaced on the same volume before the agent is stopped, and
   a minimal holder container keeps the memory-backed volume from the start of
   each visit until its save is recorded, so that no end of the agent or the
   helper empties it.
   On Kubernetes a helper killed alone keeps the last save, names the loss and the
   session stays resumable.
8. **Earlier saves and images.** Version 1 and 2 files still restore; the next
   stop writes version 3. A session that still runs in an agent image from before
   0.4.0 saves the open chat, as that image's helper can, and `status` says the
   others were not saved. After `/clear` in Claude Code such an image can't save
   the open chat, so its stop is refused, `--anyway` included, with the steps to
   copy the files out before `cancel`.

## Alternatives

| Other shape | Why not |
| --- | --- |
| A list of today's single conversations | Same result for the person, but keeps one parser per client as a gate on saving: a chat that does not parse needs special handling, every new kind of file needs a field, and Codex's forks need their bases merged on the host |
| The whole agent home | Brings settings, hooks, sign-ins and caches back into a sandbox. Codex also refuses its own database when the home's path differs |
| The clients' databases as well as the files | Not needed: every client rebuilds its list from the files |
| A store of pieces that writes only what changed | Saves writing, not space, as each stop's archive replaces the one before; needs reference counting and its own repair |
| Keep the volume instead of saving it | The volume is memory-backed, so it goes with the computer's next restart, and a move needs a copy anyway |
| One budget, `maxCheckpointBytes`, for what a save holds and for its file | Counts text that packs to a tenth at full size, so a few long chats fill a 64 MiB save that would pack them into a few MiB |
| Stream the save end to end, so that only the volume bounds it | The whole path, the stores and the moves between placements hold a save in memory; it is the next release's work |
| Estimate the packed size from a sample | An estimate can be wrong in either direction; a counted pass can't pass the bound |
| Replace a damaged chat by its last saved version | Hides the damage and loses everything since; the person gets the file with everything before the damage instead, and a new chat to go on in |

## Tradeoffs and consequences

- A session's archive holds chats its owner may have forgotten, and a move takes
  them all to the cluster. `move` and `pull` say so in their help.
- A chat damaged by the agent is no longer replaced by its last saved version.
- A session saved by 0.4.0 can't be read by an earlier CLI.
- A save's file is still bounded by a placement's `maxCheckpointBytes`, as it is
  held whole in memory on its way. Text packs well, so long chats fit; images and
  Git's history hardly pack, so a session of them is left out in the plan's order
  and named.
- A save is compressed at least twice, once to count it, and more when it is over
  its bound; each pass costs time from the stop's budget.
- A larger volume costs the helper as much memory more.
- A Kubernetes checkpoint helper that ends alone loses the visit's unsaved work,
  named, until a helper can be renewed in the same Pod.

## Revisit when

- A client needs a database to list or continue a chat, keeps chats outside these
  patterns, or compresses its chat files itself.
- A save can stream between the helper, the placements and the stores, so that the
  session's volume can be its only budget and a single pass suffices.
- A cluster session that holds more than a cluster's volume should be refused
  before its Pod is made, as on Docker.
- Kubernetes can renew a checkpoint helper in the same Pod within the trust
  boundary (an ephemeral container needs its own record).

## Links

- [Native control: what a stopped visit keeps](../reference/native-control.md#what-a-stopped-visit-keeps)
- [Checkpoint helper](../../cmd/checkpoint/README.md)
- [Install: upgrade](../guides/install.md#upgrade)
- Implementation: `internal/checkpoint` (archive, rules, capture), `internal/harness/chats.go`
  and each registry entry's `Chats`, `cmd/checkpoint`, `cmd/native-session/observer.go`
