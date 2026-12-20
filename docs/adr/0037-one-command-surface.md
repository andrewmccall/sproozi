# 0037: One command surface for local and remote sessions

Status: accepted
Date: 2026-10-20

Amended 2026-12-19: `--remote` is now `--cluster`, and help's Remote group is
Cluster ([ADR 0097](0097-cluster-says-where-remote-says-who-controls.md)). The
text below keeps its words.

## Problem and constraints

Five launch testers reviewed the whole CLI and raised the same problems. Help
and errors sent newcomers to a bare `init` that wrote a remote-only starter.
`start` needed `--workspace "$PWD" --harness codex`, and `start .` failed with a
UUID error. `run` was remote-only, so Docker users read it as the local
command. Sessions needed full UUIDs. `status` printed kilobytes of one-line
JSON. One machine had three names (`docker`, `home`, `local.name`), and help
used `home`, `placement`, `execution`, `visit` and `journaled operation`.
`sessions` started the service, undoing `service stop`. Every error looked the
same whether repeating it could help or not.

Sproozi is unreleased, so the owner asked for one coherent surface with no
aliases or compatibility shims. The owner's decisions: one name for this
machine, `local`; `run` for both local and remote work; `init` sets up local
Docker; the default root is `~/.sproozi`, chosen by `--root` or `SPROOZI_ROOT`;
remote commands name a cluster with a kubeconfig context, designed separately
in ADR 0036; no command
returns work to the user's repository yet; and there is no CLI installer for
Kubernetes.

Corrected 2026-11-16: Sproozi has been released since v0.1.0 (2026-10-22), two days
after this decision. The unreleased state is what the decision relied on to
refuse aliases and shims.

## Decision

### Commands

Help groups the commands as Sessions (`run`, `sessions`/`ls`, `status`,
`attach`, `stop`, `resume`, `cancel`, `rm`), Remote (`move`, `pull`) and Setup
(`init`, `doctor`, `service`, `credentials`, `images`, `certificates`,
`version`). `recover` and `service run` work but are not listed: errors name
`recover` when it applies, and `service start` runs the service for you.

- `run [PATH] [-- AGENT ARGS]` starts a local session on `PATH`, default `.`,
  with the configured agent; `--remote` submits a task to a cluster instead,
  and `--context` or `--namespace` imply it.
- `move ID --local|--remote [--context] [--namespace]` only relocates. The
  service accepts `local` as the name of its own placement, whatever
  `local.name` is.
- `pull ID [--context]` imports a session; there is no `--from`.
- `rm ID` deletes a stopped or cancelled session.
- `cancel` succeeds on a cancelled session.
- `credentials set AGENT|PROVIDER` and `credentials list` accept `codex` and
  `claude-code` as well as `openai` and `anthropic`.

Corrected 2026-11-16: the surface has grown. `run` takes `--login NAME` (ADR
0054) and `--max-duration DURATION|none` (ADR 0056), and `resume` takes
`--max-duration`. Remote verbs exist that this list does not show: `stop`,
`resume`, `attach` and `rm` with `--remote`, and `run --remote` without a task,
which starts an interactive session (ADR 0057; `cmd/sproozi/commands.go`,
`cmd/sproozi/remote_session.go`).

Corrected 2026-12-19: help lists `recover` under Sessions. Guides use it, so a
reader looked for it there. `service run` stays unlisted.

### Conventions

- **IDs.** Any unique prefix of a session ID works; lists show 8 characters.
  The CLI resolves a prefix from the owner's own list.
- **Output.** Text by default; `--json` everywhere except `attach` and `help`.
  Round 1 printed JSON whenever standard output was not a terminal; that hid
  behaviour behind a property users cannot see, so scripts now pass `--json`.
- **Exit status.** 2 for a command line that cannot run as written, 1 for any
  other failure. Errors start `error:`; a misspelt command, verb or flag gets
  `did you mean`. Flags are validated before anything is read or sent.
- **Retries.** A retry hint appears only when the outcome is unknown. A
  rejection, an unknown session or a stopped service has none.
- **Plain names.** This machine is `local` in flags and output (`executor`,
  `ownership` and `placement` values); the CLI maps the service's internal
  names. The service is "the Sproozi service" in messages.
- **Location.** `--root`, else `SPROOZI_ROOT`, else the root `init --root`
  recorded, else `~/.sproozi`. `--config`, `--socket`, `--id`, `--operation`
  and the revision flags stay for scripts and hand-written administrator
  setups but are hidden from help.
- **Side effects.** Session commands start a stopped service, except
  `sessions`, which never does.

### `rm`

`rm` refuses a session with a running agent, an unfinished operation or
unsettled usage, and one still being pulled. Otherwise, holding the
coordinator exclusively, it deletes the catalogue entry, the executions'
journals, and every content-addressed workspace, checkpoint and profile that
no remaining journal or catalogue entry names. It waits at most five seconds
for operations in progress, so it never stalls the service behind a long stop.
It keeps accounting and grant records and the Docker placement's record of
each finished visit, which are small and are evidence for budgets and fencing.

Corrected 2026-12-05: `rm` no longer refuses every session still being
pulled. A pull whose cluster refused its claim for good, as when another
machine pulled the session first, had no command that ended it: a repeated
`pull` was refused the same way, and `rm` refused it. `rm` now asks the
cluster again with the pull's own claim, which a cluster that recorded it
replays, so a lost claim reply is still never mistaken for a refusal. A
refusal deletes the copy and the checkpoint only it named; a granted claim
finishes the pull, and `rm` deletes nothing and asks to be run again, since
the session is now this machine's; any other answer refuses as before. The
pull itself never deletes the copy, which may be the only one of the work.

Correction (2026-11-15): `rm` no longer holds the coordinator exclusively.
Every operation holds it shared for its whole run, including a stop waiting
for a native turn, so `rm` was refused whenever any session was stopping.
It now takes only the removed executions' locks and waits at most five
seconds for an operation on one of them; the clean-up of shared content
runs under a separate content lock, which operations hold only while they
write content and while they release an execution
([ADR 0057](0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md),
section 12).

Amended 2026-12-19: in a terminal, `rm` asks before it deletes a `retained` or
`failed` session whose stop kept a checkpoint, here or with `--remote`. The
question says the work may exist nowhere else and links the way to copy it
out; the default answer is no. No command returns work to the user, so `rm`
deleted the only copy with nothing said. Sproozi cannot tell whether the work
was copied out, so it asks each time. It does not ask for a cancelled session,
which nothing can resume, one whose stop kept nothing, or a cluster's record
of a pulled session. `--yes`, `--json` and a missing terminal skip the
question, so scripts behave as before. Rejected: a line after the deletion,
which comes too late; a refusal without `--yes`, which breaks every script;
and a warning on standard error in scripts, which nobody reads in time.

### Remote seam

Remote commands reach a cluster through one file, `cmd/sproozi/remote.go`,
which calls ADR 0036's `internal/session/remote`: `selectRemote` resolves
`--context` and `--namespace` locally, `resolveRemote` reaches the executor for
the commands the CLI runs against a cluster, and `move --remote` and `pull`
send the selection to the service. (An interim build mapped a context name to
the configured `remote` or `workSources` entries; ADR 0036's wiring removed
them.)

Corrected 2026-11-16: the interim build is history. ADR 0036's wiring replaced
it and `remote` and `workSources` no longer exist.

## Alternatives

- **Keep `start` beside a remote-only `run`.** It matched the code's two
  owners but not how users think: every tester typed `run` for local work.
- **`--to NAME` for every move.** It needed users to know placement names and
  reserved names; `--local` and `--remote` say where the session goes.
- **JSON when not a terminal.** It saved scripts a flag but made output depend
  on invisible state; it also surprised testers who piped `ls` to `grep`.
- **A garbage collector for retained files.** `rm` gives the user an explicit,
  immediate way to reclaim space without guessing what may be deleted.
- **Delete placement records and inputs in `rm`.** They are fencing evidence
  owned by the placement; deleting them needs a placement contract change.
- **Keep the platform starter configuration for hand-written setups.**
  `init` no longer writes one; administrators write `config.json` from the
  documented example, and `SPROOZI_ROOT` points every command at it.

## Tradeoffs and consequences

- Scripts must pass `--json`; the verification scripts do.
- Help hides flags that the hand-written administrator setup still needs; the
  command reference lists them.
- `rm` left each finished visit's record and input in `state/docker` until
  2026-12-19. The placement now deletes them itself
  ([ADR 0020](0020-docker-placement-removes-stopped-visits.md#files-of-an-ended-visit-go-too)).
- Prefix resolution costs one extra listing request.
- On Windows, `init` creates only the private root and explains that the
  configuration is written by hand.

## Revisit conditions

- ADR 0036's context discovery lands: replace the seam's configured-entry
  lookup and accept kubeconfig files and `--namespace`.

  Corrected 2026-11-16: this condition was met. ADR 0036's context discovery
  has landed and the seam accepts `--context` and `--namespace`.
- Users need placement inputs reclaimed: give placements a release contract
  and have `rm` call it.
- A command returning work to the user's repository is designed; see
  [returning a session's work](../explanations/future-architecture/returning-work-to-the-user.md).

## Links

- [Command reference](../reference/session-commands.md) and
  [local sessions guide](../guides/local-sessions.md)
- `cmd/sproozi`, `internal/session/home/remove.go`, `internal/session/remove.go`
- [ADR 0029](0029-local-provisioning-and-lifecycle.md) for local setup and its
  amendments
