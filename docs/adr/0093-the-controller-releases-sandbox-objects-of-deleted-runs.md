# 0093: The controller releases the sandbox objects of deleted runs

Status: accepted
Date: 2026-12-05

## Problem and constraints

A run's sandbox Pod, ServiceAccount, NetworkPolicy and contract live in
`sproozi-agents`, and the run in its own namespace. Owner references cannot
cross namespaces, so only the run's `sproozi.com/agentrun-cleanup` finalizer
released them: [ADR 0014](0014-review-boundaries-and-native-contracts.md)
records how that release recovers the sandbox by the run UID and keeps the
NetworkPolicy until the Pod has stopped.

Anyone who can update an AgentRun can remove the finalizer, and the documented
users who start work hold that right, as does the remote executor. The
uninstall guide tells an administrator to remove it when the controller is
gone. A run deleted that way left its objects for ever, and its Pod ran on
outside AgentRun concurrency accounting, so caps no longer bounded it. It
stayed within its Pod limits and any ResourceQuota, and the gateway refused
it.

Force deletion and namespace deletion do not bypass a custom resource's
finalizer, so only its removal does.

## Decision

- **A second reconcile releases them.** `ReleaseDeletedRun` takes the sandbox
  name, `RunName(uid)` in `sproozi-agents`, reads the run's name, namespace
  and UID from the identity labels the controller wrote on the
  ServiceAccount, the Pod or the contract, and releases with
  `ReconcileRelease`, the finalizer's own release. An object without those
  labels, managed by another value, or whose name is not derived from its UID
  label, is never read as an owner, and every delete keeps its UID check.
- **Only a live read proves a run gone.** A NotFound from the uncached
  `APIReader`, or a run of that name with another UID, proves it. Any other
  answer, a cached NotFound included, releases nothing and retries. The
  controller creates sandbox objects only after reading their run, so a live
  read cannot miss a run that still exists, and the controller caches
  AgentRuns in every namespace, so no namespace is out of its sight.
- **It adds no timer.** Its sources are informers the manager runs: a run's
  delete event names its UID at once; the ServiceAccount informer's first
  list, at controller start, finds runs deleted while it was down, and the
  ServiceAccount is created first and deleted last, so it covers partial
  sandboxes too; the events of a deleting Pod resume a release that waited
  for it; and the cache's periodic resync replays the ServiceAccounts.

What the deleted-run release does, compared with the finalizer's:

| Step | Finalizer release | Deleted-run release |
| --- | --- | --- |
| Recover the sandbox by UID when status lacks it | yes | yes: status is gone, so always |
| Delete the Pod with UID and version preconditions | yes | yes |
| Keep the contract, NetworkPolicy and ServiceAccount until the Pod has stopped or gone | yes | yes |
| Delete the contract, then the NetworkPolicy, then the ServiceAccount | yes | yes |
| Leave a managed Pod's writer-fence finalizer to the remote executor | yes | yes |
| Clear the run's status identity and remove its finalizer | yes | cannot: the run is gone |
| Wake queued runs | yes, on the run's deletion | the deleted run leaves the live run list at once; queued runs are re-checked by the queue's 10-second poll |
| Settle the budget ledger, remove a session registration, emit events or metrics | no | no |

## Alternatives

- **A ValidatingAdmissionPolicy that refuses removing the finalizer except by
  the controller.** Rejected for now: two cluster-scoped objects to install,
  an exemption the uninstall path needs, and no help for a run already
  deleted or one an exempt administrator unblocks. Revisit as defence in depth
  if editors removing the finalizer becomes a problem in practice.
- **Document finalizer removal as an administrator's power and narrow the
  editor role.** RBAC cannot withhold `metadata.finalizers` from `update` or
  `patch`, and cancelling a run needs `patch`, so users who start work would
  lose cancel.
- **A periodic sweep.** A new timer, where informers already deliver every
  case.

## Tradeoffs and consequences

Until its Pod stops, the sandbox of a deleted run counts against no cap; a
ResourceQuota on `sproozi-agents` remains the bound while it runs. A managed
session's Pod stays, deleting, until the remote executor releases its writer
fence. Each ServiceAccount event, run deletion and deleting-Pod event costs
one live read of the run. A NetworkPolicy left alone, with no ServiceAccount,
Pod or contract, is not found: it carries no run namespace label, and the
controller never leaves one alone.

Unit tests drive `ReleaseDeletedRun`, and envtest proves the delete event and the
startup list reach it through the real manager. Only `make test-e2e` proves it
on a cluster with the installed RBAC and its scoped cache.

## Revisit conditions

Revisit if sandbox objects stop sharing a name derived from the run UID, if
the controller stops caching AgentRuns in every namespace, or if finalizer
removal becomes common enough to refuse at admission.

## Links

- [AgentRun: deleting a run](../reference/agentrun.md#deleting-a-run)
- [Security hardening](../reference/security-hardening.md#cleanup-and-state-retention)
- [ADR 0014](0014-review-boundaries-and-native-contracts.md),
  [ADR 0092](0092-the-controller-reaches-sandbox-objects-only-in-sproozi-agents.md)
- `internal/controller/deleted_run.go`, `internal/controller/deleted_run_test.go`,
  `test/envtest/deleted_run_test.go`
