# 0086: A gateway-held Copilot token serves only the recorded account requests

Status: accepted
Date: 2026-12-05

Replaces part of
[ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md#account-namespaces-and-policy-verification):
its relay of every GET under `/copilot_internal/` and `/copilot/` on
`api.github.com`, under a gateway-held token. Works towards the first
constraint of
[ADR 0076](0076-the-model-endpoint-relays-headers-by-protocol.md#problem-and-constraints).

## Problem and constraints

ADR 0048 relays every GET under Copilot's two account namespaces on
`api.github.com`. It chose prefixes because the first recording missed
`/copilot/mcp_registry`, and its evidence came from Copilot's own sign-in.

Copilot has no API authority, so under ADR 0074 the same routes are served
with a gateway-held GitHub token, the gateway's `copilot-sign-in-token`, which
is the administrator's. Under that token the prefixes let a workload GET any
path in both namespaces with the administrator's credential and read the
response, including:

- `/copilot_internal/v2/token`, GitHub's exchange of a GitHub token for a
  Copilot API token: a credential derived from the administrator's token that
  works outside the gateway and its budget;
- `/copilot_internal/user`, the administrator's login, plan, organisations
  and whatever else GitHub adds.

Constraints:

- ADR 0076: a sandbox must learn nothing about the administrator's account
  from a response. ADR 0002 and the gateway's trust boundary: a workload never
  receives a credential.
- With Copilot's own sign-in the token is the workload's already; nothing is
  gained by narrowing what it can read.
- What Copilot needs is known only from recordings: ADR 0048's of 1.0.102 and
  the CI check `hack/verify/harness-process --harness copilot-github`, which
  runs the pinned client with its own sign-in. Both show four requests on
  `api.github.com`: `/copilot_internal/user`,
  `/copilot_internal/managed_settings` (with a query of client identity and
  versions), `/copilot_internal/team_customizations` and
  `/copilot/mcp_registry`. Copilot never requests the token exchange: its
  model calls carry the GitHub token, which the gateway attaches.

## Decision

1. **Exact routes under a gateway-held token.** `Provider.HeldAccountRoutes`
   lists the four recorded GET requests, and `AccountRelay` serves only these
   when the credential isn't the harness's own. A query is accepted only on
   `managed_settings`, as recorded. Any other request under either namespace,
   the token exchange first, gets a 403 and is audited `refused_policy`. With
   Copilot's own sign-in the prefixes stay.
2. **`/copilot_internal/user` is projected, never relayed.** The gateway
   fetches it and answers with a body built from an allowlist of the nine
   fields Copilot reads, which the CI fixture answers: `login`,
   `copilot_plan` and `access_type_sku` as strings; `chat_enabled`,
   `cli_enabled` and `is_mcp_enabled` as booleans; `endpoints.api`,
   `endpoints.telemetry` and `endpoints.proxy` as https origins. A field of
   another type is left out, as is every field not listed, including any
   GitHub adds later. A response that isn't a JSON object, or is over 64 KiB,
   gets a 502. A refusal keeps its status with an empty body.
3. **The organisation's policy is still relayed.** `managed_settings`,
   `team_customizations` and `mcp_registry` are relayed unchanged on their
   exact paths. They are the policy GitHub sets for the client. Copilot
   proceeds on a 404 from the first two only for the fixture's free-plan
   account, and hiding an organisation's policy from the client is a product
   decision, not this one.
4. **One list.** `hack/verify/harness-process` treats any account request not
   in `HeldAccountRoutes` as unmodelled, and a test checks that it answers
   every one that is.
5. **Copilot's model-host relay attaches the gateway's credential.** The model
   list (`/models`) and automatic model choice (`/auto`) on Copilot's plan
   hosts forwarded the harness's own `Authorization` in every mode, which
   under a gateway-held token is a placeholder GitHub refuses. They now carry
   the gateway's token, as model calls do.

   Corrected 2026-12-09: from Copilot 1.0.106 the model list is `GET /meta`
   (ADR 0048), which also carries the plan's Auto tiers, with each tier's
   eligibility, and GitHub's service notices. It is relayed unchanged under
   the gateway's token, as `/models` is.

What a workload can still read under a gateway-held token: the nine `/user`
fields, among them the administrator's `login`, plan and SKU, and the
Copilot hosts, which name the plan; and the three policy bodies of their
organisation. This meets ADR 0076's constraint for everything but those, and
for credentials entirely.

## Alternatives

- **Exact routes, relayed raw.** Closes the token exchange but leaves the
  `/user` body, with the administrator's organisations, as GitHub sends it,
  and whatever GitHub adds. Rejected.
- **Answer the token exchange with a placeholder.** Copilot never calls it,
  so a placeholder protects nothing that is exercised, and every other path
  would stay open. Rejected.
- **Relay and strip credential fields.** A deny-list can't be closed: a field
  GitHub adds is relayed until someone lists it. Rejected.
- **Stop relaying the policy paths, or replace `login`.** Would leave the
  workload nothing of the account, but whether Copilot works without them is
  proven only for the fixture's account, and hiding an organisation's policy
  changes what Copilot enforces. Left to the owner (below).

## Tradeoffs and consequences

- A Copilot release that requests another account path under a gateway-held
  token is refused there until the path is reviewed and added. The CI check
  runs Copilot with its own sign-in, where the prefixes still serve, and flags
  any new path against the same list.
- Not verified with the real client in token mode: `make
  verify-harness-process` runs `copilot-github` with Copilot's own sign-in. A
  field Copilot reads from `/user` beyond the nine, under token mode, would be
  missing.
- **Open owner decision:** whether to stop relaying `managed_settings`,
  `team_customizations` and `mcp_registry`, and whether to replace or drop
  `login`, under a gateway-held token.

## Revisit when

- A real-client run of the pinned Copilot with a gateway-held token shows
  whether it needs `login`, and how it behaves on a refusal from each policy
  path; then decide the open owner decision above.
- Copilot is recorded requesting a new account path, or reading a new `/user`
  field.
- GitHub documents these endpoints.

## Links

- [Copilot account requests](../guides/model-provider-auth.md#copilot-account-requests)
- `Provider.HeldAccountRoutes` in `internal/endpoints/model/providers.go`,
  `projectCopilotUser` in `internal/endpoints/model/copilot.go`,
  `RelayRoute.Project` in `internal/endpoints/model/signin.go`
- Tests: `TestCopilotGatewayTokenServesOnlyRecordedAccountPaths`,
  `TestCopilotGatewayTokenProjectsTheUserResponse`,
  `TestCopilotOwnSignInKeepsTheAccountNamespaces`,
  `TestCopilotModelHostRelayUsesTheGatewayToken`,
  `TestFixtureModelsExactlyTheGatewaysCopilotAccountRequests`
