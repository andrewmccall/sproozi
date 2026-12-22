# 0020: The Docker placement removes a stopped visit's resources

Status: accepted
Date: 2026-10-18

Corrected 2026-11-24: failed removals have an owner. The local service retries them at start and every five minutes (see "A failed removal has an owner" below), so the consequence below that they stay until removed by hand no longer holds. A start-up sweep now exists, driven by the placement's records, not by labelled containers. This was recorded in ADR 0041 on 2026-10-21 and moved here when that record was removed.

Extended 2026-12-19: the placement also deletes its files of an ended visit (see "Files of an ended visit go too" below). Until then nothing deleted them, so each resume left a copy of the session until `local.retainedBytes` refused the next one, and `sproozi rm` freed none of it.

Extended 2026-12-20: a container that someone else removed counts as ended when the same Docker is proven (see "A container that someone removed" below). Until then every command on such a session was refused for ever, also after an ordinary `docker container prune`.

## Problem and constraints

Each Docker visit creates an agent, a checkpoint helper and a network anchor
container, named `spz-<hash>-agent|helper|anchor`, and a tmpfs workspace volume
named `spz-<hash>-workspace`. The placement stopped these containers but never
removed them or the volume. A developer machine had 114 exited containers
after a week of sessions. The shared bridge network is configured by the
administrator and is not created per visit, so it does not leak.

The Kubernetes placement deletes the exact Pod after it records the stop. Its
`WriterFenced` record lets it treat a missing Pod as one it removed, and the
writer fence finalizer stops the Pod vanishing without its knowledge.

The Docker placement has no finalizer. A container can disappear because
someone else removed it, possibly while it was still running. So `Abort`
re-observes the exact agent container even after a stop is recorded: a
retained receipt is not current evidence that the writer stopped. Removal must
not weaken that rule. A missing container alone is no evidence of a stop: the
Docker that was asked may never have had it.

## Decision

The placement removes a visit's containers and workspace volume itself, inside
`Stop`, `Abort` and `AbortPreparation`, once the stop is durable. Removal does
not wait for the coordinator.

A visit is removable when its record is in phase `stopped` or `aborted` with
the writer fenced and a sealed receipt retained, or in phase
`preparation-aborting` with every created container stopped. A `stopped` record
already holds its retained checkpoint. A visit whose usage is still unknown
keeps its containers, so a later `Abort` can retry sealing against the same
container.

Removal has two record markers in the placement's private record:

1. The placement stops each recorded container again, confirming that Docker
   reports it exited, then saves `removing`.
2. It removes the agent, helper and anchor by their exact container IDs, then
   the volume after checking its recorded identity, then saves `removed`.

With `removing` saved, a container that is absent by name, or whose name now
holds a different container ID, is one this placement removed. A container that
is still present must be stopped before removal, so a container restarted by
someone else is stopped and removed rather than trusted. Each step is
idempotent, and a retry continues from the last saved marker.

After `removed`, `Stop`, `Abort` and `Inspect` answer from the retained record
without calling Docker. Before `removing`, a missing container is an error unless
it was proven to be removed (see "A container that someone removed").

A removal failure never turns a durable stop into an unknown stop. `Stop` and
the first `Abort` return the recorded result and leave removal for a retry. A
replayed `Abort` still fails if the exact agent container is present and cannot
be confirmed stopped.

### A container that someone removed

After a computer restarts, all containers of a running visit have ended, and
`docker container prune` then removes them. `stop`, `cancel` and the service's
check for ended agents treat such a container as ended, under two conditions
(`internal/runtime/docker/removed.go`):

- **It is the same Docker.** Docker has the visit's volume with the recorded name,
  label, options and creation time, or it reports the daemon ID that was recorded
  before the visit's first container was created. Another Docker, as after a change
  of Docker context, never had the container, and its agent may still run elsewhere.
- **Nothing else could write.** No container carries the visit's label or mounts its
  volume, except the ones that the visit recorded.

When the helper is still there, the stop saves the work as for any agent that ended.
When it is gone too but the volume is not, a new helper on the volume saves it, once
the placement has named the restore that the first helper acknowledged (`checkpoint
adopt`): the new helper's own receipt is empty, and nothing on the volume, which the
agent can write, may stand in for it. Only
when the volume is gone, or empty, does the session resume from its last save and say
that later work is lost. The volume is memory, so it is empty once every container on
it has ended, as after a computer's restart; the new helper then finds no restored
pair, and says so with its own exit code. So a stop replaces a helper that ended,
and has it take the restore over, before it stops the agent, while the agent still
holds the volume. The visit also has a holder, which it starts with the agent so that a
helper or an agent that ends alone can't take the volume with it: a
container of the same image with no network and no capabilities, a read-only root
and the volume mounted read-only, which does nothing but wait (`checkpoint keep`).
It holds the volume throughout, and above all while the agent is stopped and the helper saves, so a helper
that ends then is replaced as above and the save goes on: a failed try, not lost
work. The holder is stopped once the save is recorded and removed with the visit's
other containers, or on cancel; one that an earlier stop left is found by its name
and used again. The same holds for a helper or holder that a stop made after it
removed the one recorded, if the service ended before it recorded the new one: the
next stop or cancel finds it by its name, checks it as any of the visit's
containers, and records it (added 2026-12-21). Pausing the agent instead would also keep the volume, but would skip
the agent's own graceful exit, which writes its chats. When every container has
ended, as after a restart, the volume is empty: the new helper says so,
as it does for a pair that the agent
replaced with a link or a file. That can never change, so it is no reason to try
again. Every stop checks what it needs, whatever an earlier one got to: the record
says when the helper has not yet taken the restore over, and the next stop asks it
again, which changes nothing once done. Only a failure that may pass, such as a
command cut short, is tried again. Without the proof, the commands are refused and name the likely cause. A
visit recorded before 0.4.0 has no daemon ID, so only its volume proves it. A
daemon started from a copy of another's data directory, such as a cloned VM disk or a
restored backup, reports the same ID; that needs the person's own host setup, and is
accepted.

### A failed removal has an owner

`Stop` and `Abort` return success once a stop is durable and leave a failed
removal for the next call. A coordinator has no reason to make that call, so
stopped containers and their volume could stay until someone ran `docker rm`.
The local service owns the retry. `Placement.ReleaseStopped` walks the
placement's records and finishes removal for every durably stopped or aborted
visit not yet marked removed, under the same operation lock as `Stop` (it skips
a visit whose lock is held and tries it on the next sweep). The service runs it
once at start and every five minutes (`internal/session/home/release.go`,
`internal/runtime/docker/release_sweep.go`). A retry that fails is logged and
left for the next sweep, so a durable stop never becomes an unknown stop.

A periodic sweep with no lock was rejected: it could race a concurrent `Stop`
for the same visit. Reusing the operation lock and the existing idempotent
removal avoids a second removal path.

### Files of an ended visit go too

The placement keeps three files for each visit. Who needs them, and until when:

| File | Needed by | Until |
| --- | --- | --- |
| `KEY.input`, what the visit started from | a repeated `Prepare`, and a stop that saves only files | the stop |
| `out-DIGEST.checkpoint` or `.workspace`, what the stop kept | a repeated `Stop`, `Abort` or `Inspect` | the execution's journal has stored it |
| `KEY.json`, the record | all of these, the removal above and the certificate rotation | both of these, and the containers are removed |

Everything else reads home's copies: the next visit's input, a repeated operation
ID, a pull or move, and the status of an ended visit.

`Placement.Prune` deletes all three once the record says `removed` and the
execution's journal is done with the visit: the operation that made it has ended
and the visit isn't the active one. The journal says so only after home has stored
the checkpoint, and never takes it back. The record goes last, so an interrupted
prune is finished by the next. Files that no record names, as an interrupted
preparation, stop or prune leaves, go as well, unless a stop runs or a record is
damaged.

- A missing journal means that `sproozi rm` removed the session. If the catalogue
  still names the execution, the journal was lost, and the files stay.
- A record that can't be read or used stays with its files. The service log names
  it.

Home keeps two more copies of each checkpoint, in its catalogue and its execution
journal, under the same limit. They follow the same rule: a stopped session needs
only the checkpoint of its last stop, or the workspace it starts again from.

A session can't go on when one of these files can't be used:

- its catalogue entry,
- the journal of its current execution, or of its last one if home has no checkpoint
  of that,
- the checkpoint or workspace that it starts again from. Home compares it with its
  digest once, the first time it relies on it, and repairs its own copy of a
  checkpoint from the execution's if that is whole.

One function judges such a file, and every command, clean-up and `sproozi doctor` use
its verdict. The session is **damaged** only on proof that the content is lost: the file
is missing from a folder that is there, or its bytes were read and are empty, not valid,
of an earlier version, or not those of its digest. Only then may `sproozi rm` delete the
session. A whole file that this release refuses **needs an update**. Everything else,
such as a file's mode, owner or link, or an error nobody thought of, makes the session
**unusable** for now. For both, `rm` refuses and the message names the way back.

The proof must hold when the session is deleted. So the request carries the verdict that
the person confirmed, home refuses if it has changed, and it judges again after it
stopped the containers. While an entry can't be read but may be whole, no execution that
may be its own is called damaged.

The default is to keep, because a wrong `rm` can't be undone and a wrong refusal can.
The cost is that a file damaged into other valid JSON has no way out but a backup.

What such a file would have named is unknown, so home deletes no checkpoint or
workspace at all meanwhile. No other session depends on it: each
is listed, stopped, resumed and removed as before, and this one is listed with the file
and the way out. For a damaged one that is `sproozi rm ID`, which reads none of its content.
It cancels the executions whose journals can be read. One whose journal can't is
ended from the placement's own records. `sproozi doctor` names the same command.

The service does all of this when it starts, every five minutes, at `rm`, and before
it decides whether there is room for a run, resume or pull. So files that earlier
releases left go the first time a service with this rule starts.

## Alternatives

- **Delete the files inside `Stop`.** The coordinator hasn't stored the
  checkpoint then, so a crash between the two would lose the only copy.
- **Let the coordinator tell the placement after each stop.** A lost call leaves
  the files for ever, and it needs another rule for what earlier releases left.
- **Remove after the coordinator finalizes the visit.** This needs a new
  placement method and coordinator calls on every stop, move, cancel and
  recovery path, plus recovery for a crash between finalizing and removing.
  The placement already knows when its own evidence is durable, as the
  Kubernetes placement does.
- **Remove without a record.** A later call could not tell this placement's
  removal from someone else's, so it would either trust absence, breaking the
  writer-fence rule, or fail forever after a successful removal.
- **Remove before usage is sealed.** The home gateway seals from its ledger and
  does not need the container, but a visit with unknown usage is the case an
  operator investigates. Keeping its containers costs little and keeps the
  physical fence observable for the sealing retry.
- **Sweep labelled containers on startup.** A sweep needs the same record to
  decide which containers are safe to remove, and it adds Docker work to
  `OpenPlacement`. It may still be added for removals that never get a retry.

## Tradeoffs and consequences

- A retried `Stop` that previously returned without engine calls now retries
  removal when `removed` is not yet recorded. Its result is unchanged.
- If removal fails after the coordinator has accepted the stop, and nothing
  calls `Stop` or `Abort` for that visit again, the containers and volume stay
  until removed by hand. They carry the `sproozi.com/execution` label.
- An aborted visit with unknown usage keeps its containers until an `Abort`
  retry seals its usage.
- Records gain two optional fields, `removing` and `removed`. The record
  version stays 2. Records written before this change have neither field and
  are removed on their next `Stop` or `Abort`.

## Revisit when

- Removal failures leave containers often enough to need a startup sweep.
- The coordinator gains a step after finalization that every placement must
  implement.
- Docker offers a way to stop a container being removed without the
  placement's knowledge, comparable to a Kubernetes finalizer.

## Links

- [ADR 0018](0018-coordinator-owns-every-visit.md) defines the stop outcomes
  this decision relies on.
- [ADR 0009](0009-runtime-backends-and-sealed-accounting.md) requires unknown
  stop or usage to keep the allowance held.
- Implementation: [Docker placement](../../internal/runtime/docker/placement.go),
  [engine](../../internal/runtime/docker/engine.go) and
  [record](../../internal/runtime/docker/placement_store.go).
- Tests: `internal/runtime/docker/cleanup_test.go` covers removal after stop,
  abort and cancelled preparation, replay from the record, a missing container
  without the record, and convergence after an engine failure. Live Docker
  removal was not run for this change.
- [Docker placement README](../../internal/runtime/docker/README.md) and
  [session mobility guide](../guides/session-mobility.md#recover-or-cancel).
