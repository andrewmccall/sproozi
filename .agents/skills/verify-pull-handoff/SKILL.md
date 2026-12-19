---
name: verify-pull-handoff
description: Check a change to how Sproozi hands a session from a cluster to the machine that pulls it (the executor's begin, claim and remove; the service's pull, rm of an importing session and pull operation; the CLI's pull and rm --cluster) against the TLA+ handoff model with `make verify-formal`. Use when a change touches a covered file below, or when two machines own one session or a pulled session is on none.
---

# Verify the pull handoff

The model is [`PullHandoff.tla`](../../../hack/verify/formal/pull-handoff/PullHandoff.tla).
It covers one stopped session on a cluster executor and the machines (homes)
that pull it with one shared cluster credential. The promise it checks:

> At most one machine ever holds the session as its own and runs it. A machine
> that repeats its own pull, after any lost reply or restart, finishes it. A
> pull never claimed can be replaced by another machine's, and then never
> claims.

The harm when it breaks: two agents continue one conversation, or the session
is on no machine and its work is lost. Up to v0.3.1 the first happened with two
plain `sproozi pull ID` commands, because every machine sent the same
operation. Each test drove one machine, so none saw it.

## Does the change touch the model?

Coverage, confirmed against the code at the sync commit
**`2046d451540c28cddbed34b7cbe0cb18759dbe0e`**:

| Code | Model action or definition |
| --- | --- |
| `internal/work/export.go`: `export` (both `conflict` checks, `r.Transfer`, `r.Pulled`, one `save` under the session's lock); `internal/work/legacy.go`: `exportLegacy`, the same rule for a version 1 record | `Accepts`, `Export`, `Answer`, `AnswerLate` |
| `internal/work/remove.go`: `Remove`, `removable` (a session being pulled is refused, a pulled one needs `pullFinished`) | `RemoveRemote` |
| `internal/session/home/pull_operation.go`: `pullOperation`, `serviceID`, `sharedPullOperation` | `Own` |
| `internal/session/home/catalog.go`: `Pull` (a recorded entry keeps its source and operation; the entry is saved before the claim), `claimPull`, `claimRefused` | `Begin`, `Claim`, `Receive` |
| `catalog.go`: `Resume` (needs `Claimed`) | `Resume` |
| `internal/session/home/executors.go`: `reachPullSource` | `BeginAgain` |
| `internal/session/home/remove.go`: `removeUnfinishedPull`; `Remove` of a claimed session | `RemoveImporting`, `RemoveOwned` |
| `cmd/sproozi/session.go`: `request` sends an operation only with `--operation` | `Own` |
| `cmd/sproozi/remote_session.go`: `removeRemote`, `pullFinishedHere` | the guard of `RemoveRemote` |

`GiveUp` is a broken connection or a service that stops before it saved the
reply; what the service saved (`st`, `op`) survives. `Upgrade` is the new
release's service opening the old one's entries.

Run `git diff 2046d451540c28cddbed34b7cbe0cb18759dbe0e -- <the files above>`. If it
is empty, the model still describes the code: run the check. If not, read each
hunk against its row and decide whether the action still says what the code
does. The model does not read the code, so a guard removed from `export.go`
passes `make verify-formal` until you make the same change in the model: set
the matching constant, or edit the action, and see which property fails.

## Run it

```sh
make verify-formal
go test ./internal/session/home -run 'Machine|PullOperation|PreviousRelease'
go test ./internal/work -run 'ANewPull|RepeatingBeginExport'
```

`make verify-formal` runs `hack/verify/formal/run.sh` with the pinned TLC and
one worker; it needs Java 11 or later. Every configuration in
`hack/verify/formal/pull-handoff/` has an expected result there. These nine
took 14 seconds of processor time on 2026-12-19, about as much again as the
stop protocol's seven, in the CI job `checks`. The Go tests
in `internal/session/home/handoff_test.go` drive the same steps through real
services and a real executor over HTTPS, so they catch a guard lost in the code.

| Configuration | Expected | What it is |
| --- | --- | --- |
| `current` | pass | Two machines, each with its own operation; up to two abandoned requests reach the executor late |
| `upgrade` | pass | One machine starts on v0.3.1 or earlier and is upgraded at any point between requests; adds `HandedOverIsHeld` |
| `shared-operation` | fails `OneOwner` | Both machines on v0.3.1 or earlier: the bug |
| `claim-not-final` | fails `NoFork` | `export` without `r.Pulled && r.Transfer != operation` |
| `claim-after-replacement` | fails `ReplacedPullNeverClaims` | `export` without `claim && r.Transfer != operation` |
| `rm-without-asking` | fails `HandedOverIsHeld` | `removeUnfinishedPull` deletes the entry without asking the executor |
| `reach-refused`, `reach-repeated`, `reach-upgraded` | fail their `Never...` property | Not bugs. Each claims that the passing design never reaches a state it should: a replaced pull refused, a claim repeated after its reply was lost, an old release's pull granted after the upgrade. A pass here means the model has become vacuous |

A failing variant prints its trace as action names. Read every TLC result,
pass or fail, with the `/statechart` skill.

On 2026-12-19 each guard the variants drop was also removed from the code at
the sync commit, and a Go test failed each time: `claim-not-final` and
`shared-operation` in `handoff_test.go`, `rm-without-asking` there and in
`TestRemoveOfAPullItsSourceGrantsFinishesIt`, and `claim-after-replacement` in
`TestANewPullReplacesAnUnclaimedOne` of `internal/work`.

## Real bug or modelling error?

Map each step of the trace to its row above and check that the code allows that
order; a step the code cannot take is a modelling error, so fix the model. Then
replay it in `handoff_test.go`: `newCluster` is a real executor, `newMachine` a
machine, `wire` loses the reply to a begin or a claim, `restart` is the next
service process, and `importing` is an entry the old release recorded. A trace
that reproduces is a bug. Change neither the property nor the model to make it
pass.

## When the code changes on purpose

Change the action its row names, and keep each variant failing. Add a variant
for any bug you fix in covered code, with a row in `run.sh`. Move the sync
commit forward only after you have read every covered hunk since it and
confirmed that the model describes the code at the new commit. The decision is
[ADR 0087](../../../docs/adr/0087-a-remote-session-the-executor-keeps-always-has-an-exit.md)
section 2.

## Bounds and what is not covered

Two machines, one session that has already stopped, and one request at a time
per machine, as the service's session lock ensures. At most two abandoned
requests arrive late, in `current` only.

Known gaps, none of them checked:

- **Two machines both on an earlier release**, or both left `importing` by one:
  the executor cannot tell them apart. That is `shared-operation`.
- **A late claim after `rm`.** `HandedOverIsHeld` is not checked with late
  requests, because it fails. A machine gives up on a claim still on its way,
  another machine replaces the pull, the first removes its copy and begins
  again, and then the old claim arrives. The session is then claimed by a
  machine without an entry. Running `pull` there again finishes it, since the
  machine's operation is always the same. Only an upgrade between the two
  leaves it claimed by the shared operation, which no machine can repeat.
- **A state directory copied to a second machine**, which shares its ID, and an
  explicit `--operation` given on two machines.
- **Liveness**: that an `importing` session can always be finished or removed.
- **Everything before the stop and inside a removal**: submit, cancel, stop,
  resume and move on the executor, its removal mark and its crash window
  (`finishRemoval`), and sessions that start from this one.
- The checkpoint's digest and content, the export's validation, retention
  bounds, revoked projects, `executors.json` beyond `BeginAgain`, and the HTTP
  and control-socket layers. A pass covers the model under these bounds, not the
  code.
