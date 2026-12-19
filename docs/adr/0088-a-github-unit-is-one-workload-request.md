# 0088: A GitHub unit is one workload request, charged before its first upstream request

Status: accepted
Date: 2026-12-05

Replaces part of
[ADR 0070](0070-gateway-routes-declare-admission-and-requests-record-one-decision.md):
its record that a GitHub pull request charges each upstream request, read-back
included. It also changes the GitHub row of
[ADR 0082](0082-a-budget-the-gateway-cannot-account-is-answered-503-on-every-route.md):
GitHub refuses a spent budget with `BudgetRefusal`, and can no longer meet the
ledger after a pull request was created. The rest of both records is
unchanged.

## Problem and constraints

`github.pull_request` budgets are counted in units, which the AgentPolicy
reference called "upstream requests". The GitHub handler charged one unit in
`doHTTP`, for every request it sent to GitHub, including the requests it makes
for its own checks:

| Workload request | Upstream requests | Units charged |
| --- | --- | --- |
| git discovery, upload-pack or receive-pack | 1 | 1 |
| GraphQL repository or pull request read | 1 | 1 |
| REST pull request create | create, read-back | 2 |
| GraphQL pull request create | repository resolve, create, read-back | 3 |

The resolve finds which repository a GraphQL create names, so the gateway
can check it against policy. The read-back confirms that the pull request
GitHub created has the run's head branch and an allowed base. Neither is the
workload's request; the workload cannot skip or repeat them.

Charging them separately had three effects:

- With one unit left, a REST create was sent, GitHub created the pull
  request, and the read-back's charge was refused. The workload got 502
  `pull request read-back failed`, the record had no `artifactURL`, and a
  retry met GitHub's refusal of a second pull request for the branch. A
  GraphQL create with two units left did the same.
- A GraphQL create with its budget spent was refused at the resolve and
  answered 403 `repository not permitted by policy`, a policy refusal for a
  budget limit.
- Every other exhausted GitHub request was answered 502 `upstream request
  failed`, though nothing was sent upstream. Both answers tell an agent to
  look for a fault or retry, when only a larger budget helps.

Constraints:

- The gateway never makes a write and then reports it failed for a reason of
  its own. Its checks must not be able to fail for budget, or for an
  unavailable ledger, after GitHub has created the pull request.
- A budget refusal names the budget, never a policy or an upstream failure.
- Per-request charges happen before the upstream call and are never refunded
  (ADR 0070, ADR 0028).
- A request refused by policy, or refused by the gateway for its own reasons,
  before anything is sent upstream, costs nothing.
- An unavailable ledger is still answered 503 `budget_unavailable` (ADR 0082).

## Decision

1. **A unit on GitHub is one workload request.** The handler charges one unit
   for each request the workload makes: git discovery, upload-pack or
   receive-pack, a GraphQL read, a REST create or a GraphQL create. The
   requests the gateway makes for its own checks, a GraphQL create's
   repository resolve and a create's read-back, are not charged. Every create
   costs one unit on REST and on GraphQL.

2. **The charge comes after every check that can refuse the request and
   before its first upstream request.** `Handler.charge` spends the unit just
   before `forward` and `forwardPRCreate` send the request, and in a GraphQL
   create just before the resolve. A request the policy refuses, or the
   gateway refuses because it has no GitHub token or cannot build the
   request, costs nothing. `doHTTP` no longer charges. Every upstream request
   of a workload request follows its one charge:

   | Workload request | Upstream requests, in order | Units |
   | --- | --- | --- |
   | git discovery, upload-pack or receive-pack | git | 1 |
   | GraphQL read | read | 1 |
   | REST create | create, read-back | 1 |
   | GraphQL create | resolve, create, read-back | 1 |

   A GraphQL create whose repository resolves outside the policy has made
   one upstream request and is charged its unit, as a create GitHub refuses
   is.

3. **A spent budget is refused as a budget limit: 403 with the budget's
   message.** The charge answers through `gateway.BudgetRefusal`, as package
   installs, egress and named MCP do: 403, a text body with the budget's
   message, for example `budget exhausted: 1 units used, limit 1`, and outcome
   `refused_budget`. An unavailable ledger is answered 503
   `budget_unavailable`, as before. ADR 0082 leaves each endpoint its own
   status for a refusal. GitHub's own API reports an exhausted limit as 403,
   which `git` and `gh` treat as final; a 429 would invite retries that cannot
   succeed. `git` prints a text body on discovery as `remote: <message>`
   before `The requested URL returned error: 403`.

### Amendment: a created pull request is always recorded

Amended 2026-12-19. The constraint that the gateway never reports a write it
made as failed for a reason of its own covered the budget only. The create and
its read-back still ran on the workload's connection, so a workload that left
after the create was sent had the pull request recorded as not allowed, without
an `artifactURL`. Any failed read-back did the same.

4. **A create, once sent, does not depend on the workload's connection.** The
   create has 1 minute and the read-back 15 seconds. Nothing is sent for a
   workload that has already left. Nothing waits for either at shutdown: a
   gateway that exits during a create leaves no record of it, as it does for
   every request in flight that is not a model call.
5. **A created pull request is recorded as allowed.** `artifactURL` still means
   that the read-back matched the pull request to the policy. Otherwise the
   record has `unverifiedArtifactURL` and `unverifiedReason`. If the read-back
   could not be made, the workload gets GitHub's reply, because a 502 invites a
   retry that GitHub refuses. If the read-back shows a pull request that does
   not match, the reply is withheld as before.

A second field, rather than `artifactURL` with a flag, keeps `artifactURL` safe
to read alone. Waiting for a create at shutdown was rejected: it could hold an
exit for over a minute. Revisit that if records lost to a restart matter.

## Alternatives

- **Charge every upstream request, as before, and reserve them all before
  the write.** A REST create would reserve two units and a GraphQL create
  three, before the first upstream request, so nothing could fail after the
  write. A unit would still bound GitHub calls exactly. Rejected: a create
  GitHub refuses, or a resolve that finds the repository outside policy,
  would pay for read-backs and creates that are never sent, and charges are
  never refunded; the gateway would also need a charge of several units for
  per-request endpoints, which `gateway.Spend` does not have. To switch,
  replace `Handler.charge` with a charge of the operation's whole count, two
  or three units, at the same place, and change the reference's unit.
- **Charge each upstream request and skip the read-back when the budget is
  spent.** The workload would get its result, but the read-back is the
  gateway's check that the created pull request is the run's. Rejected.
- **The dispatcher charges one unit per request.** ADR 0070 rejected this,
  partly because GitHub pull requests spent once per upstream request. This
  record does not adopt it: the GitHub handler still charges, once, after its
  own policy checks, so a request it refuses still costs nothing.
- **Charge after the GraphQL resolve and its policy check.** A create whose
  repository is outside policy would cost nothing, but a create with a spent
  budget would still send the resolve before being refused. Rejected: a
  spent budget sends nothing upstream.
- **Keep GitHub's 502 `upstream request failed`, or answer 429.** The 502
  names a failure that did not happen; a 429 says retry. Rejected for 403
  with the budget's message.

## Tradeoffs and consequences

- A GitHub unit now bounds workload requests, not GitHub API calls: at most
  three GitHub calls stand behind one unit (a GraphQL create), and two
  behind a REST create. A run's GitHub budget no longer bounds its GitHub
  API calls one to one.
- A create costs one unit where it cost two or three; existing budgets admit
  more creates.
- Nothing the gateway does for its own checks can fail for budget or for an
  unavailable ledger after a pull request is created. ADR 0082's consequence
  that an outage met at the read-back is answered 503 no longer happens.
- An exhausted GitHub request is answered 403 with the budget's message,
  where git, REST and GraphQL reads and creates answered 502 `upstream request
  failed` and a GraphQL create could answer 403 `repository not permitted by
  policy`. The outcome stays `refused_budget`.
- The GitHub App installation token is fetched from GitHub by the token
  provider, which caches it until 30 seconds before it expires, for every run
  the gateway serves. That request is not charged to any run, before or after
  this change.
- The recorded outcomes (`internal/endpoints/github/testdata/outcomes.txt`)
  now list each case's upstream requests, so the table above is checked.

## Revisit conditions

- A unit must bound GitHub API calls, for example to keep within GitHub's
  rate limit per run; then reserve the whole operation, the first
  alternative.
- The gateway makes another request of its own for a workload request, or a
  workload request may make a varying number of upstream requests.
- GitHub budgets gain monetary pricing.

## Links

- Implementation: `internal/endpoints/github/handler.go` (`charge`,
  `forward`, `forwardPRCreate`, `doHTTP`),
  `internal/endpoints/github/graphql.go` (`handleGraphQLPRCreate`)
- Tests: `internal/endpoints/github/charge_test.go`,
  `internal/endpoints/github/created_record_test.go`,
  `internal/endpoints/github/outcome_record_test.go` and its
  `testdata/outcomes.txt`
- Reference: [endpoint budgets](../reference/agentpolicy.md#endpoint-budgets),
  [budget answers](../reference/agentpolicy.md#budget-answers)
- Related: [ADR 0070](0070-gateway-routes-declare-admission-and-requests-record-one-decision.md),
  [ADR 0082](0082-a-budget-the-gateway-cannot-account-is-answered-503-on-every-route.md)
