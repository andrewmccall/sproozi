# Selected native checkpoint helper

`checkpoint` transfers one stopped harness conversation and its Git workspace as
a bounded artifact. Build it into the trusted helper image at
`/usr/local/bin/checkpoint`. The placement owns admission, transport authentication,
quota-backed storage, actual writer fencing and activation. This command does
not infer a fence from a native journal, hook or process exit.

New artifacts use version 2 with explicit `harness: codex` or `claude-code`,
exactly one matching native component, and the workspace component. Client versions do not determine compatibility. Version 1 Codex artifacts have a separate
explicit decoder; they do not create a default client for new launches. A move
cannot switch kind. Metadata contains `harness`, `threadId`, `turnId`, `sha256`
and `bytes`; it describes continuity, not authority or finalized usage.

## Managed helper lifecycle

The trusted runtime starts this command as the helper container's PID 1:

```sh
/usr/local/bin/checkpoint hold --deadline RFC3339NANO_DEADLINE
```

It retains the bounded workspace mount after the agent stops. The helper's
`/tmp/sproozi-checkpoint` directory, control socket and restore receipt are private
to that container, not shared with the native worker. The deadline also
ends the helper: the execution's for a task, and 5 minutes after it for an
interactive session, whose work is saved in that time. The placement supplies a managed checkpoint on stdin while the
agent remains inert:

```sh
/usr/local/bin/checkpoint prepare --harness codex \
  --max-bytes 8388608 < checkpoint.json
```

A helper that ends before the visit is saved, as when it is killed or the computer
restarts, is replaced by a new one on the same volume. The new helper has no restore
receipt of its own, so it refuses to capture until the placement, which saw the
first helper acknowledge the restore, names it:

```sh
/usr/local/bin/checkpoint keep --deadline TIME
```

`keep` runs a container that only holds the visit's volume, mounted read-only, with
no network and no capabilities, until its deadline or until it is stopped. A Docker
volume is memory, which only a container that mounts it keeps: a stop starts the
holder before it stops the agent, so that a helper that ends while it saves can be
replaced and the save goes on.

```sh
/usr/local/bin/checkpoint adopt --harness codex --sha256 DIGEST [--thread ID]
```

`adopt` checks that the restored pair is on the volume and records it as this
helper's acknowledged restore. A different digest than one already recorded is
refused. The agent may have changed the folders' modes, so only that both are
folders is checked. Anything else ends with 66, naming the path: no
`/workspace/session` at all (a Docker volume is memory, which ended with the last
container that mounted it), a part missing, or a link or a file in a folder's
place. No helper can ever save from that volume, so the visit's work is lost.
Taking over the same restore again changes nothing, so a placement asks on every
stop until one has. A helper before 0.4.0 doesn't know `adopt`, and that visit's work is then
lost, as it was before.

`prepare` validates the selected kind and native continuity before publishing
the pair under `/workspace/session`. It doesn't look at the conversation's
instructions: the trusted launch supplies the approved ones.
`--instruction-digest` is still accepted, for placements that name it, and not
compared. The resulting pair is
`workspace` plus `codex` or `claude`. Publication happens only after both staged
components restore successfully.

The helper persists an exact restore receipt, `restore.json`, in its private
directory. Each write replaces it atomically (temporary file, `fsync`, rename).
It holds the artifact metadata and a `stage`: `restoring` is written before the
pair is published and `restored` once the published pair is durable, so an
interrupted restore always leaves a receipt naming how far it got. An identical
retry of a `restored` receipt returns the same metadata; a retry of a
`restoring` one removes whatever the interrupted restore left at the target and
restores again, which is safe because the agent stays inert until `prepare`
succeeds. A conflicting artifact fails closed, and a target with no receipt is
never adopted or removed. `capture-stopped` refuses to run without a `restored`
receipt, and `finish` refuses while the receipt is `restoring`; repeating
`prepare` completes that restore. For an initial local conversation, stdin instead contains
the captured workspace artifact:

```sh
/usr/local/bin/checkpoint prepare-workspace --harness claude-code \
  --max-bytes 8388608 < workspace.json
```

This publishes the workspace with a fresh empty selected native home. Its receipt
has an empty harness conversation ID (`threadId`); the stock client generates the UUID later. It accepts
no instruction digest or caller-supplied thread ID.

After the placement independently confirms the exact worker container stopped,
capture the selected native/workspace pair through the surviving helper:

```sh
/usr/local/bin/checkpoint capture-stopped --harness claude-code \
  --home /workspace/session/claude --workspace /workspace/session/workspace \
  --thread NATIVE_UUID \
  --include-ignored needed.bin --max-bytes 8388608 > checkpoint.json
```

For Codex select `--harness codex --home /workspace/session/codex`. The command
writes the artifact to stdout. Whole native homes, Git configuration/hooks, credentials
and launch preferences are excluded; only the selected rollout/transcript and
workspace state travel. `--include-ignored` repeats for explicitly selected
individual ignored files. The placement retains that immutable selection through
all visits and seals. A working-tree entry the capture refuses for its own
content, such as a symbolic link, a nested repository or a selected file that
is no longer an ignored regular file, is left out rather than failing the
capture; the artifact's workspace manifest counts and lists what was left out
(`omitted`), and `checkpoint.Omitted` reads it. Anything else unsafe, in the
working tree as a whole or in Git's history and index, fails capture.

A session stopped at its deadline is captured with one of two other commands,
which take the same options except as noted
([ADR 0101](../../docs/adr/0101-a-deadline-saves-the-work-as-it-was.md)):

- `capture-interrupted` also takes `--unended-turn`. With `'*'` the
  conversation's last turn may lack an end, and the checkpoint marks it as
  interrupted. The placements use this for every interactive session. With a turn ID only that turn may, for a visit that resumed an
  interrupted conversation and had no turn of its own.
- `capture-files` takes no `--thread`. It captures the workspace alone.

### Capture results

Each capture command says why it failed with its exit code, defined in
`internal/checkpoint` (`exit_codes.go`), which the placements import
([ADR 0083](../../docs/adr/0083-a-stop-leaves-out-what-its-capture-refuses.md)):

| Code | Meaning |
| --- | --- |
| 0 | The artifact is on stdout, including when it left working-tree entries out. |
| 65 | The stopped state was refused: it is a property of the fenced bytes, so capturing again fails the same way. The conversation file has no completed turn, names another conversation, is not a plain file, is absent, or cannot be read because of its own permissions; a native directory fails the safety checks; the state exceeds `--max-bytes`; neither `/tmp` nor the volume has room for a copy of Git's objects; or the continuity check fails. |
| 74 | The capture could not be carried out: an I/O error from the volume or the output, anything else. Repeating it may succeed. |
| 75 | A part of the save failed, such as Git killed for lack of memory, and is noted in `/tmp/sproozi-checkpoint/notes`. Capture again: a part that failed twice is left out and named, the smallest loss first. |

`check-stopped` takes the same flags and `--most-bytes`, the highest limit a
person can set. It runs beside the agent and prints, as a JSON string, what
`capture-stopped` would find: `saves`, `over_limit` (only a limit above
`--max-bytes`, up to `--most-bytes`, saves it), `no_room` (neither place below has
room for Git's objects), `too_large` or `damaged`.

The helper limits its own memory use to about 256 MiB beyond what a checkpoint
itself needs. With a 63 MiB checkpoint it peaks below 400 MB, so give it at least
512 MiB. The capture commands copy Git's objects to `/tmp`, or to the session's
volume when they don't fit. `check-stopped` chooses the same place, but only adds up
their sizes when that is the volume, which the running agent can write to.

Every other command exits 1 on any failure, as every command of a helper
older than these codes does. The reason is on stderr either way, after the
line prefix `Checkpoint operation failed:`, which every release writes
(`checkpoint.HelperFailurePrefix`).

Once the placement has retained the artifact and finalized usage receipt:

```sh
/usr/local/bin/checkpoint finish
```

`finish` acknowledges termination to the helper's private PID 1. It supplies no
proof that the agent stopped and must not precede capture/receipt retention.

The helper's exit ends its container, which can kill the `finish` command
before its exit status reaches the placement. So after it replies, the helper
waits for `finish` to read the reply and close, at most 10 seconds, and then
exits 0. It exits 0 only after a finish: its deadline, `SIGTERM` and every
error exit 1. `finish` keeps its connection open for writing until it has
read the reply; the helper half-closes after replying, which ends that read.
A Kubernetes stop whose `finish` exec fails anyway is complete when the Pod
shows this container terminated with code 0 within 15 seconds
([ADR 0068](../../docs/adr/0068-a-lost-finish-is-proven-by-the-helpers-end.md)).

## Inert restore and limits

For a separate controlled inspection, restore a checkpoint into an absent
destination owned by the caller:

```sh
checkpoint restore --destination /absolute/private/absent-session \
  --max-bytes 8388608 < checkpoint.json
```

`restore` selects the explicit artifact kind, including the recognized version 1
Codex format. It accepts no `--harness`, source home, thread, instruction digest
or ignored-file selection. This is inert restoration, not managed admission;
it does not start a native process or reconstruct credentials. Claude is placed
under the destination's project path while historical transcript rows remain
unchanged.

Operations default to 64 MiB and one minute; explicit bounds allow at most 1 GiB
and ten minutes. Managed callers supply their smaller approved checkpoint limit.
Encoded-byte limits alone do not bound Git extraction: the caller also needs
quota-backed staging and process/resource limits. Native parsing stays within
the supported state subset, including supported foreground tools and the
observed recovered Claude 429 shape followed by a new successful assistant leaf.
Claude transcript inspection does not establish its live Stop acknowledgement.
An unresolved retry cannot reuse earlier completion. Background tasks, subagents,
compaction and broad long-history compatibility remain unsupported or unassessed.

See [ADR 0008](../../docs/adr/0008-selected-native-and-git-checkpoints.md),
[ADR 0011](../../docs/adr/0011-native-session-compatibility-and-completion.md) and the
[production mobility fixture](../../hack/verify/session-mobility/README.md) for
the selected-state decisions and genuine Codex/Claude round-trip verification.
