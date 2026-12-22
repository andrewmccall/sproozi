# 0097: "Cluster" says where a session runs, "remote" how it is controlled

Status: accepted
Date: 2026-12-19

## Problem and constraints

Since [ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md) and
[ADR 0037](0037-one-command-surface.md), `--remote` has meant "in a Kubernetes
cluster". The agent vendors use the word for something else: controlling a
session from a phone or a browser, as in Claude Code's Remote Control and
Copilot's `--remote`. Sproozi runs those same agents, so one word had two
meanings in one command line. Sproozi also expects to offer that kind of
control itself, and it would then have had no word left for it.

Sproozi has few users, so a break is cheap now and dearer later.

## Decision

The owner decided on 2026-12-19:

- **Cluster** is where a session runs. `--cluster` replaces `--remote` on
  `run`, `sessions`, `status`, `attach`, `stop`, `resume`, `cancel`, `rm`,
  `recover` and `move`, with the same behaviour. `--context` and `--namespace`
  still imply it. `--local`, `--context` and `pull` keep their names.
- **Remote** is controlling a session from a phone or a browser. The word is
  reserved for that: a command `sproozi remote [ID]` with `--off`, and a
  `--remote` switch at start, as in `run --cluster --remote`. Neither exists
  yet. Corrected 2026-12-19: both exist, defined by
  [ADR 0098](0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md),
  and `--remote` stays an unknown flag on the other commands.
- **No compatibility period.** `--remote` is an unknown flag, with no alias
  and no special message. The command fails while its flags are parsed, before
  it reads, starts or sends anything.
- **Words people read** follow: a remote executor is a cluster executor,
  remote work is cluster work, and help's Remote group is Cluster.
- **Names programs read** do not change: the Service label, the ConfigMap, the
  token audience, the RBAC resource, JSON fields and values, stored records
  and Go identifiers. The
  [cluster executor reference](../reference/cluster-executors.md#what-the-executor-publishes)
  says why the label keeps its name.

Other records keep the words they were written with. Where one says `--remote`
or "remote executor", read `--cluster` and "cluster executor".

## Alternatives

- **Keep `--remote` and find another word for phone access.** Nobody's scripts
  would break. But the clash with the vendors stays, and the new feature would
  need a word that no vendor uses for it.
- **Accept both flags for a time.** This is the usual courtesy to scripts. It
  delays the new meaning, and a script that missed the change would one day
  get phone access instead of a cluster, with no error. An unknown flag fails
  at once.
- **A special error naming `--cluster`.** It would help for a few weeks and
  then have to be removed to give the flag its new meaning. The help the error
  points to lists `--cluster`.
- **`--kubernetes` or `--k8s`.** These name the technology exactly, but the
  CLI's messages already say "cluster".
- **Rename the label and the other stored names too.** Every administrator
  would have to change manifests in step with the CLI, for names that users
  never type.

## Tradeoffs and consequences

- Scripts and habits that use `--remote` break, and say so at once.
- An older service, executor or CLI may still say "remote" in its messages.
  The protocols between them are unchanged, so versions mix as before.
- Code and manifests still say remote where a person reading the docs sees
  cluster. `GLOSSARY.md` lists the old words.

## Revisit conditions

- The executor's manifests change incompatibly for another reason: the label
  and its sibling names could change with them.

## Links

- [Session commands](../reference/session-commands.md#cluster-commands) and
  [cluster executor access](../reference/cluster-executors.md)
- Glossary: [cluster](../../GLOSSARY.md#cluster) and
  [remote](../../GLOSSARY.md#remote)
- `cmd/sproozi/commands.go`, `cmd/sproozi/parse.go`
- Amends [ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md) and
  [ADR 0037](0037-one-command-surface.md)
