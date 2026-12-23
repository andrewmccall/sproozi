# 0051: Sessions may run without usage limits

Status: accepted
Date: 2026-10-30

Amended 2026-12-22: every usage limit is optional, for every capability, on
this machine and on a cluster
([below](#amendment-every-usage-limit-is-optional-2026-12-22)). The first
decision covered only the model allowance of a local session.

Partly supersedes [ADR 0010](0010-managed-session-authority-and-admission.md)'s
fixed finite ceilings.

## Problem and constraints

Local setup gave every session a 200,000-unit model allowance. Claude Code
spends about 11,000 units a call, so a session ran out after some 18 calls.
The agent then saw only refused calls and proxy errors, and the person at the
terminal could not tell why. A local session is interactive: the person
running it watches it, and pays the provider directly. The allowance protected
them from little and stopped ordinary work.

Every allowance key also grants its capability, so leaving `model.inference`
out turns model access off rather than lifting its limit. Usage must still be
counted and finalized, because checkpoints, moves and the session's status
report it.

## Decision

An allowance limit is either a positive bound or none: `"bounded": false` with
`"value": 0`, the form `costMicros` already used. `model.inference` may have no
unit limit. Until 2026-12-22 every other capability, such as `mcp.NAME` or a
native gateway, still needed a positive unit bound, because its units count
calls the administrator approved.

Corrected 2026-11-25: a configured limit is a positive bound or none. In a
journal entry and a wire launch, which carry the allowance a session has left,
a limit bounded at 0 records an allowance that has been used up
(`session.Limit.Exhausted`); a launch holding one is refused, and a receipt is
checked against its allowance by `session.Limit.Fits` through
`session.CheckUsage`. The configuration checks (`AllowanceProblems` in
`internal/session/home/settings.go` and the allowance check of
`cmd/session-profile`) refuse a configured bound of 0 and say what to write
instead: a positive bound, `"bounded": false` for no cost cap, or leave the
allowance out to forbid the capability.

`sproozi init` writes `"model.inference": {}` with neither limit. An existing
configuration still holding the earlier default of exactly 200,000 bounded
units with no cost cap becomes no limit when setup runs again; any other value
is the operator's choice and stays.

The gateway accounts an unlimited session as before: each call reserves what
its plan can bound, settles to trusted usage, and adds that to the session's
ledger. With neither limit the gateway reserves nothing, so no call needs to
run alone; calls that would otherwise reserve everything remaining run
alongside each other. No stream is cut, because no reservation is held.

### Amendment: every usage limit is optional (2026-12-22)

The first decision left two limits mandatory: a unit limit for every
capability but the model, and on Kubernetes one for the model too, so a session
without a model limit could not move to a cluster. Both made someone choose a number
when they wanted none, and stopped work its owner had started and was
following. The owner's rule is that limits make sense for an autonomous agent,
and not for a session a person starts and then runs remotely.

One rule, `session.Allowance.Valid`, now holds for every capability, on this
machine and on a cluster. An allowance with no limit grants its capability, and
one left out forbids it. Scope rules, such as servers, tools, repositories and
namespaces, don't change. A cluster executor's own sessions and tasks have no
limit where its `allowances` have none. A session with no limit can move there
and back and still has none. Its usage is counted and finalized at each visit.

An administrator can still set a limit, in the executor's `allowances` or in
`AgentPolicy.spec.budgets`. Either one refuses a session that has none for that
capability. Sproozi doesn't give the session the cluster's limit instead,
because a move never changes an allowance. A policy budget added while such a
session runs applies to its next call.

The shipped examples keep their limits, because they run autonomous work.

**A zero is no limit only when a record states it.** A registration, a grant
and a policy hold a limit as a number, where 0 is none. For every capability but
the model, a stray 0 used to be refused. It no longer is, so each place that
could produce one is closed:

- An allowance used up is bounded at 0. `session.Allowance.Ceiling`, the only
  conversion to a number, refuses it.
- A journal entry, a wire launch, a gateway or placement record and a
  registration must state each limit in full. One that leaves out any part does
  not decode. Every release has written them in full, so earlier records read
  as before.
- A person's configuration may leave a limit out for none. It is refused if it
  holds `null`, a `value` without `bounded` or the same capability twice, since
  each may be a limit written wrongly.
- A capability absent from an allowance, a registration or a grant is refused,
  not read as 0.

The executor answers only `denied`, and doesn't say which check failed. The
service on the person's machine knows which capabilities the session has no
limit for, so it adds their names to the error.

## Alternatives and accepted tradeoffs

- **A much larger default**, such as 5,000,000 units. It keeps every allowance
  finite, but any fixed number either stops long sessions or protects no one.
- **Treating a missing `model.inference` key as unlimited.** It would make the
  key's absence mean two things, a grant and no limit, while for every other
  capability absence means no grant.
- **A unit limit for every capability but the model** (chosen 2026-10-30,
  replaced 2026-12-22). MCP and native calls may have no provider bill to fall
  back on, so their bounds were the only check on them. That holds for an
  autonomous agent. For a session a person starts, the bound only stopped the
  work partway through.
- **A separate way to write no limit in stored records**, such as a flag beside
  the number (2026-12-22). It would change the registration format and the
  AgentPolicy API. Requiring both numbers to be present gives the same safety.
- **Giving an unlimited session the cluster's limit when it moves there**
  (2026-12-22). The move would succeed, but the session would get a limit its
  owner didn't choose and could stop partway through its work.
- **Keeping the limit mandatory on a cluster** (2026-12-22). An administrator
  who wants no limit would write a very large number, which protects no one.

The cost is that a runaway agent can spend without a Sproozi limit. For the
model, the provider's own limits and the person watching the terminal are the
check. MCP and other tool calls may also cost money or reach a provider's rate
limit, and nothing in Sproozi stops them. Set a bound in the capability's
`allowances` entry to restore one.

On a cluster the risk is greater. A session or task there may run with no one
watching, so a runaway agent has no Sproozi limit unless the executor or the
policy sets one. A deadline (`maxDuration`, `maxExecutionDuration`) bounds
its time, and the provider's own limits still apply.

## Revisit when

- Sproozi starts work that no person asked for, such as scheduled work, which
  should have a limit by default.
- An unwatched session with no limit runs up a cost its owner didn't expect, or
  uses up a rate limit that other work needs.
- One executor or one local service serves people who don't pay for their own
  usage.

## Implementation

- `session.Limit.Valid`, `session.Allowance.Valid` and
  `session.Allowance.Ceiling` in `internal/session/types.go`.
- Strict records and configuration: `session.Allowances` and
  `session.CheckConfigured` in `internal/session/allowances.go`.
- Configuration and policy: `AllowanceProblems` in
  `internal/session/home/settings.go`, `approvedPolicy` in
  `internal/session/home/compose.go`.
- Gateway: `validateAllocation` and `Open` in
  `internal/gateway/docker/owner.go`; `CeilingValid` in
  `internal/gateway/grant.go`.
- Cluster: `validateConfig` in `cmd/session-profile/main.go`; `validateConfig`
  and `ceilings` in `internal/runtime/kubernetes/placement/placement.go`;
  `Allowance` and `Ceilings` in
  `internal/runtime/kubernetes/registry/registry.go`.
- The added reason: `explainDenied` in `internal/session/home/service.go`.
- Accounting: `Meter.ReserveRequest` in `internal/budget/requests.go`.
- Setup: `renderConfig` and `mergeConfig` in `internal/localsetup/install.go`.
- [Local installation reference](../reference/local-installation.md#defaults).
