# 0087: A remote session the executor keeps always has an exit

Status: accepted
Date: 2026-12-05

Extends [ADR 0057](0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md),
[ADR 0065](0065-a-revoked-project-settles-interactive-sessions.md) and
[ADR 0066](0066-a-contradicted-retained-record-refuses-work-and-never-blocks-an-end.md).

## Problem and constraints

The remote executor's session catalogue (`internal/work`) refuses some
requests on purpose, to keep work from running under the wrong rules. A
review on 2026-12-05 found four places where a refusal, or a removal, left a
session with no command that ends it:

1. **A changed binding.** Each record's first launch names the executor's
   harness, placement name and instructions digest, and a project session's
   association names its template. Reading a record refused one that differed
   from the executor's configuration, and `Open` failed on the first such
   record. The example runtime tells administrators to change the
   instructions and the digest together. Doing that while the catalogue kept
   any session made the executor crash-loop, and the old sessions could not be
   listed, pulled or removed until the configuration was rolled back.
2. **A lost pull.** `begin` bound the first pull operation and refused every
   other one. If the machine that began a pull lost it, for example a pull
   given `--operation` on a machine that was then wiped, the session stayed
   `exporting`: another pull, `cancel`, `resume` and `remove` all answered
   `conflict`.
3. **A revoked project.** `remove` checked the project's membership first.
   Once a project no longer admitted the installation, its retained sessions
   could not be removed and kept their place in `maxSessions` and
   `retainedBytes` until an administrator restored the membership.
4. **An unrecorded execution.** A resume interrupted between the
   coordinator's `Create` and the catalogue's save, then run again with a new
   operation (the CLI picks one per invocation), left an execution that no
   record listed. Removing the session left its journal, which kept naming the
   session's checkpoint, so that content was never collected.

Constraints:

- ADR 0066's rule: a record that cannot be trusted refuses new work, and
  never blocks an end.
- Nothing starts work under a binding the administrator has replaced.
- Pull stays a one-way transfer that a claim with the bound operation and the
  checkpoint's digest completes once (ADR 0012, ADR 0057 section 5).
- The stored formats of the record, the journal and the removal mark stay as
  they are.

## Decision

### 1. A changed binding refuses new work, not reads or ends

The catalogue reads a record whatever binding it started under, and checks
the record's own identity as before. `bindingChanged` compares the first
launch's harness, placement name and instructions digest, and the
association's template, with the executor's, and names the first that
differs. A session whose binding changed starts no more work:

- the driver does not start its first visit (`actStart`, `actRecoverStart`);
- `resume` and `attach` answer `conflict`.

Everything else works as before: `list`, `info`, `begin`, `claim`,
`remove`, `cancel`, `stop`, `recover` of an unsettled stop or cancellation,
and the exit sweep. New work may start from such a session's revision with
`workspaceFrom`. That reads only the source's workspace, checks the source's
export against the launch it stopped under (`ValidateExport`), and runs the
new session under the executor's binding.

The view derives a problem from the session's phase; nothing is stored. A
`retained` or `failed` session says `pull or remove it`; one the coordinator
never received says `cancel it`; a started, unsettled one says `cancel it`
(`stop or cancel it` when interactive) after an instructions change. After
any other change it says to restore the previous harness, placement name or
template, end the session, then change it again. That is because ending it
needs the placement: the Kubernetes placement refuses the visit of another
template (`conflict`) or harness (`invalid_request`), and the coordinator has
no placement under the old name. An instructions change does not stop an
end: an end checks the visit's registration against its own launch, not
against the executor.

Another principal is still refused at `Open`: session IDs derive from the
principal, so a catalogue of another principal is not this executor's.
Stored version 1 records are read the same way.

### 2. A new pull replaces one that was never claimed

`begin` with an operation other than the bound one replaces the transfer
while it is not claimed. A repeat of the bound operation is the same pull.
`claim` still needs the bound operation and the checkpoint's digest, and once
claimed the session is never pulled again. Only the home principal can call
`begin`.

Amended 2026-12-19: the operation belongs to the installation as well as the
session. Until v0.3.1 the CLI derived it from the session's ID alone, so a
plain `sproozi pull ID` from any machine repeated the same operation. The
executor therefore answered a second machine's `begin` and `claim` as a replay
of the first's, and both machines owned and resumed the session. The service
now derives the operation from the session and a random ID that it keeps in
`service-id.json` in its state directory, made durable before its first use
(`internal/session/home/pull_operation.go`). So:

- A repeat from the same installation, after any lost reply or restart, is
  still the same pull.
- Another installation's pull is another operation. It replaces an unclaimed
  one, and the existing check refuses it once the session is claimed.
- An entry home already recorded keeps its own operation, so a pull that an
  earlier release began finishes after an upgrade, and `rm` of it asks with
  the recorded one.
- The earlier shared operation, which an older CLI still sends, counts as
  no operation, since it says nothing about who sends it. Any other
  `--operation` is used as given.
- A version 1 record now follows the same rule: a new operation replaces one
  not yet claimed. Before, only the shared operation let another machine
  continue a lost machine's pull of such a record.

The executor cannot tell two machines apart that both still send the shared
operation, so neither can be refused before one is upgraded. Refusing that
operation on a claimed record would strand a pull whose claim reply was lost
before the upgrade.

A model of this handoff is checked by `make verify-formal`
(`hack/verify/formal/pull-handoff`).

### 3. Removal does not check project membership

Membership is the installation's, not the caller's. Only the home
principal's authorization admits `remove` (the work token gets `403`), and a
removal starts nothing, so `remove` no longer checks it. `list` and `info`
still hide a revoked project's sessions, so the owner removes one by the ID
it was listed under before the revocation.

### 4. Removal releases the executions a session never recorded

`remove` reads every journal and settles each execution that names the
session but that the record does not list (`releaseUnrecorded`). It cancels
each one through the coordinator, which ends any visit it has, with an
operation derived from the execution. It then adds the execution to the
removal mark and removes it with the session. A failed cancellation fails
the removal and keeps the session, and a repeated removal continues the
same cancellation. A journal that cannot be read is logged and kept, as at
home (ADR 0063).

The executor releases only on `remove`; home also releases on `resume`. An
executor resume's execution ID is derived from the session and the
operation, so a resume repeated with the same operation adopts the
execution it created (ADR 0057 section 8). Releasing on resume would first
have to tell that execution apart from those of other operations. That is
left for later.

## Alternatives

- **Refuse at configuration load instead (1).** The executor would name the
  sessions to pull or remove first. This keeps reads strict, but the only
  exit is still to roll the configuration back, and it changes nothing for a
  session that is running.
- **Drop the binding check entirely (1).** The placement already refuses a
  launch with another digest, placement name or harness, so nothing unsafe
  would start. But the refusal would surface as an unexplained placement
  failure, and a `resume` from a turnless stop would start under the new
  instructions.
- **Refuse `workspaceFrom` from such a session (1).** This is stricter, but
  starting new work from the old revision is how the owner carries the work
  forward under the new binding.
- **Let the ends of another template, harness or placement name work (1).**
  This needs the placement to serve visits under a binding other than its
  own, which is a placement change of its own and outside the catalogue.
- **`cancel` abandons an unclaimed export, or `remove` takes an explicit
  flag for one (2).** Each needs a new meaning or a new wire field, and
  `remove` would delete the work. Both leave the same home `importing` entry
  behind as the chosen rule.
- **Use the installation ID that `sproozi init` records (2, 2026-12-19).** It
  is 32 bits, belongs to setup, and a hand-written configuration has none.
- **A new random operation for each pull, kept only in home's entry (2,
  2026-12-19).** This needs no stored ID, but a `begin` whose reply was lost
  would no longer be repeated, only replaced, and a claim that reached the
  executor late could leave the session with an operation nobody holds.
- **The executor identifies the caller's machine (2, 2026-12-19).** One
  ServiceAccount serves all of a person's machines, so this needs a new wire
  field that says no more than the operation already does.
- **List a revoked project's sessions (3).** This would let the owner find
  them, but it changes the documented rule that an unavailable project lists
  nothing.
- **Delete a revoked project's sessions automatically (3).** This
  contradicts "configuration removal is not a storage deletion".
- **Record the execution before `Create` (4).** The driver would then
  read an execution the coordinator lacks as one not yet received and create
  the first launch, not the resumed one. ADR 0063 rejected the same at home.
- **Refuse removal while an unrecorded execution ran (4).** This would add a
  `conflict` that no command clears.

## Consequences

- An administrator may change the executor's instructions with sessions
  kept. Changing its template, harness or placement name strands an
  unsettled session until the previous value is restored, as before, but the
  executor starts and the session's problem says so.
- A session claimed with the shared operation cannot be pulled again by
  anyone on this release, also not by its own machine once that has removed
  its copy. Pulling it again used to work by accident, from any machine.
- A state directory copied to a second machine carries the ID with it, and
  the executor takes both for one installation. The reference says so;
  nothing detects it.
- A machine that still holds a pull whose operation another pull replaced
  gets `conflict` on its claim. At home that `importing` entry refuses every
  command but `pull`. That is a gap at home, not on the executor.
- `remove` lists and reads every journal the executor keeps, and may wait
  for a cancellation through the placement.
- The CLI explains a `conflict` from `resume` or `attach` by the session's
  phase, not by its problem. For a stopped session whose binding changed it
  suggests `resume`, which is refused again.

## Revisit conditions

- The placement serves visits of another binding, so the restore exit is no
  longer needed.
- An executor resume records its execution before `Create`, or releases on
  resume.
- Home gains an exit for an `importing` entry whose claim is refused.

## Links

- Implementation: `internal/work/catalogue.go` (`bindingChanged`,
  `bindingProblem`), `internal/work/driver.go`, `internal/work/interactive.go`,
  `internal/work/export.go`, `internal/work/remove.go` (`releaseUnrecorded`),
  `internal/session/home/pull_operation.go`
- Tests: `internal/work/changed_binding_test.go`,
  `internal/runtime/kubernetes/placement/changed_binding_test.go`,
  `internal/work/abandoned_pull_test.go`,
  `internal/session/home/handoff_test.go`,
  `internal/work/revoked_remove_test.go`, `internal/work/unrecorded_test.go`
- Reference: [remote executors](../reference/cluster-executors.md#changing-the-executors-harness-placement-name-instructions-or-template),
  [removing sessions](../reference/cluster-executors.md#removing-sessions),
  [projects and revisions](../reference/projects-and-revisions.md)
- Related: [ADR 0012](0012-retained-work-and-fresh-session-continuations.md),
  [ADR 0063](0063-a-session-releases-executions-it-never-recorded.md)
