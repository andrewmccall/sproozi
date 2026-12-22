# 0047: Every credential mechanism for every harness

Status: accepted
Date: 2026-10-22

## Problem and constraints

The gateway held every model provider credential: an OpenAI or Anthropic API
key, or one ChatGPT plan sign-in it refreshed itself
([ADR 0002](0002-native-cli-harnesses-and-model-protocols.md),
[ADR 0026](0026-single-gateway-refresh-owner-with-recreate.md)). Each harness
received a placeholder key, and the gateway replaced it on every model call.

That couldn't use the subscriptions people already pay for, such as a Claude
or ChatGPT plan signed in from the stock client, or GitHub Copilot's own
sign-in. Gateway-held keys still matter: organizations use API keys under
their own agreements, and a key the sandbox never sees is the stronger
boundary. A first form of this decision removed gateway-held keys, and a
second made Claude Code a special case. Both were reversed the same day: the
person choosing a mechanism owns its provider terms, and per-harness code
would have to be repeated for each new harness.

## Decision

- **Three mechanisms, offered to every harness.** The gateway holds an API
  key; the gateway holds a sign-in (a stored token, or a ChatGPT plan sign-in
  it refreshes); or the harness signs in itself and the gateway forwards that
  credential. Each harness offers every mechanism its provider's API accepts.
- **Provider facts are data, not harness code.** One table in
  `internal/endpoints/model/providers.go` lists, for each provider, its model
  authorities (an API host, the `chatgpt.com` backend a ChatGPT-signed-in
  client calls, and Copilot's per-plan hosts), its sign-in relay routes, the
  account requests it makes on a host another capability owns, and the
  headers a gateway-held token needs. Each harness registry entry adds only where its
  stock client keeps its login file (`SignInFile`). The gateways build routes
  from these; nothing branches on the harness.
- **A host can carry path routes.** A route may serve path prefixes with their
  own capability and handler. Copilot's `/copilot_internal/` account requests
  on `api.github.com` use this beside the GitHub pull-request capability, and
  the leak check treats each path route as its own owner, so Copilot's GitHub
  token is refused in a pull request on the same host.

  Corrected 2026-11-24: Copilot's account requests are GET requests under two
  prefixes, `/copilot_internal/` and `/copilot/`
  ([ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md#account-namespaces-and-policy-verification)).
- **Compressed requests are decoded.** A model request with a gzip or zstd
  `Content-Encoding` is decoded before inspection and forwarded uncompressed,
  so every mechanism inspects the same JSON.
- **Forwarding keeps inspection.** For a harness that signs in itself, every
  model authority of its provider forwards the harness's credential headers
  (`modelauth.Workload`). Model routes keep TLS inspection, capability checks,
  refusal of hidden background work, audit, `diagnose` and token accounting,
  and never record the credential. A request with no credential is refused
  before budget is reserved. The provider's sign-in relay passes only its
  sign-in and refresh requests, unrecorded and uncharged.

  Corrected 2026-11-20: the relay is uncharged but not unrecorded. It audits
  each request's path, status and refusal reason, never its body, query or
  tokens (`internal/endpoints/model/signin.go`).
- **The gateway refuses a forwarded credential elsewhere.** `LeakGuard` keeps
  each run's forwarded credentials in memory until the run's maximum duration
  has passed, and refuses any inspected request to another authority whose
  URL, headers or streamed body contain one.

  Corrected 2026-11-20: a URL or header refusal is now audited, naming the
  route and never the credential
  ([ADR 0070](0070-gateway-routes-declare-admission-and-requests-record-one-decision.md)).

  Extended 2026-12-05: the guard stored every value a workload sent, so one
  run could grow shared gateway memory without limit. It now holds at most 64
  values of at most 8 KiB for one run (`MaxWatchedCredentials`,
  `MaxWatchedCredentialBytes`), and releases a run's values when its lifetime
  ends, without waiting for other traffic. It remembers every credential a
  forwarding route sends upstream, each `X-Api-Key` value and each
  `Authorization` value whatever its scheme, where it used to remember one.
  A value past either bound is never stored, and nothing is evicted to make
  room, since an evicted or unstored value could then leave unrecognized.
  Instead the run is refused from then on: the request that carried the value,
  every new value on a forwarding route, and every request on any other route,
  whether or not it carries the value, each with an audited refusal that says
  to start a new run. Values already remembered keep working on their
  forwarding routes. So a run that presents more than 64 sign-in values, for
  example through many refreshes, or one longer than 8 KiB, loses its other
  requests; nothing the guard refused before is now allowed.

  Extended 2026-12-05: the guard checked nothing on a forwarding route, so a
  credential a run sent to one provider could be sent to another provider's
  forwarding route, as that provider's credential or in the body. Each
  forwarding route now names its provider (`gateway.Route.ProviderCredential`,
  set from the provider table's `Name`), and a remembered value belongs to
  the first provider it was sent to rather than to a route. Every forwarding
  route of one provider shares its sign-in: OpenAI's API and the `chatgpt.com`
  backend; Copilot's three plan hosts and its account routes on
  `api.github.com`; Anthropic's one API host. On a forwarding route the guard
  now refuses another provider's value in the credential headers, the URL,
  other headers and the body, as it does on every other route; the
  provider's own values pass, and a new value is remembered for it. The
  `api.github.com` routes outside Copilot's account prefixes forward nothing,
  so Copilot's token is still refused in a pull request there. Past the
  bounds, a provider's remembered values keep working on its routes, another
  provider's are refused there and a new value is refused. A body is checked
  only when the run holds another provider's value, with the same streaming
  check as other routes: nothing is buffered beyond the last 8 KiB − 1
  bytes, and the whole body is checked however long; the model handler and
  relays refuse a stopped body with `credential_leak_denied`, recorded
  without the value. Still accepted: a value is recognized only after it has
  been sent once, so a value sent first to the wrong provider belongs to that
  provider and the harness's own calls with it are then refused; a
  compressed request body is checked as sent, before the gateway decodes it,
  so a value inside one is not recognized; encoded or split values and
  uninspected traffic get past it as before.

  Extended 2026-12-20: a long session of a client that renews its token often
  could reach the 64 values and lose its other requests. A full list now first
  forgets a token that ended more than an hour ago by its own `exp`, which
  allows for clocks that differ and a provider that accepts a token a little
  longer. Only a JSON Web Token whose `exp` is a plain whole number counts. The
  signature isn't checked, so a sandbox can write any `exp`, but each value is
  remembered whole: a changed copy is another value, and the real one stays. An
  opaque token stays too. The refusal now says to stop and resume the session,
  because each visit starts with an empty list. The guard also checks requests
  for remote control that carry the provider's own sign-in: a value in their
  body or another header is refused, because what they create at the provider
  may belong to another account ([ADR
  0098](0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)).
- **Budgets keep counting tokens.** Reservations, settlement and the optional
  pricing table are unchanged for every mechanism.
- **MCP, GitHub and destination credentials stay on the gateway.**
  [ADR 0001](0001-mcp-capabilities-through-shared-gateway.md) is unchanged.

### How each mechanism is configured

| Mechanism | Local (`sproozi init`) | Kubernetes gateway | Kubernetes sandbox |
| --- | --- | --- | --- |
| Gateway-held API key | Default; `--credential-file`, `--credential-stdin` or the prompt | `openai-api-key`, `anthropic-api-key` | Placeholder key |
| Gateway-held sign-in token | `--token` with a key input; `providerTokenKind: token` | `openai-sign-in-token`, `anthropic-sign-in-token`, `copilot-sign-in-token` (a GitHub token) | Placeholder key |
| Gateway-held ChatGPT plan sign-in | `--chatgpt`: browser sign-in, stored in `credentials/chatgpt-session.json` | `MODEL_AUTH_MODE=chatgpt` | Placeholder key |
| The harness's own sign-in | `--sign-in`: a persistent login volume per installation and placement | `MODEL_AUTH_MODE=workload` and no key or token for the provider | `clientConfig.signIn`: a Secret delivered as a file and, optionally, an environment variable; no placeholder |

Corrected 2026-11-20: "Placeholder key" in the Kubernetes sandbox column is
the placeholder the harness's client sends, which the controller sets in the
Pod only for some harnesses; see
[ADR 0071](0071-a-pod-gets-a-key-placeholder-only-for-a-client-that-reads-it.md).

Corrected 2026-11-24: the harness's own sign-in is kept per named login, a
volume per installation, placement and login locally, and a claim per harness
and login on Kubernetes, beside the Secret; see
[ADR 0049](0049-named-logins-share-a-live-store.md#decision)
(`LoginVolume` in `internal/runtime/docker/placement.go`, `LoginClaim` in
`internal/runtime/kubernetes/sandbox.go`).

A Kubernetes gateway chooses per provider: a key, then a token, then, in
workload mode, forwarding. One gateway can hold an OpenAI key while Claude Code
signs in itself.

### Where a harness's own sign-in lives

Removed 2026-11-24: where a login is stored, how it reaches a session and how
it is saved back is decided in ADR 0049, under
[Decision](0049-named-logins-share-a-live-store.md#decision) (a live store per
named login, replacing the single volume file and the copy at launch and back
at exit) and
[How a login store is prepared and delivered](0049-named-logins-share-a-live-store.md#how-a-login-store-is-prepared-and-delivered)
(the Docker helper and the Secret, moved there unchanged).

## Evidence

All with deterministic providers unless stated:

- Claude Code 2.1.302's login-file behaviour: moved 2026-11-24 to
  [ADR 0049](0049-named-logins-share-a-live-store.md#evidence).
- Codex 0.163.0, with a real ChatGPT sign-in through a recording proxy on the
  user's machine (method, path and status only; two account routing fields
  read once): model calls go to `chatgpt.com/backend-api/codex/responses`;
  Codex completes with only `codex/models`, `wham/accounts/check` and
  `wham/settings/user` allowed and plugins, ChatGPT's connector MCP
  (`ps/mcp`), analytics and usage refused; with WebSocket upgrades refused it
  falls back to HTTPS; it refreshes at `auth.openai.com/oauth/token` and
  writes a mounted `auth.json` in place; its terminal offers device-code
  sign-in. Account routing fields must be `NO_CONSTRAINT` in the fixture.
- Copilot's recorded sign-in evidence: moved 2026-11-24 to
  [ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md#evidence).
- `make verify-local-onboarding` passed both ways with the stock clients:
  gateway-held keys for Codex and Claude Code, and with `SIGN_IN=1` each
  harness's own seeded sign-in, every model request carrying it. That run
  found that a ChatGPT-signed-in Codex compresses its request bodies (zstd,
  its `enable_request_compression` feature), so the model handler decodes
  gzip or zstd before inspection, bounded like any body, and forwards plain
  JSON; another encoding is refused.

## Alternatives

- **Remove gateway-held keys.** One mechanism, but it drops the stronger
  boundary that organizations using API keys rely on.
- **Make Claude Code a special case.** Two credential models and code to
  repeat for each harness.
- **The gateway runs each provider's sign-in.** The person can store a
  provider-issued token instead; a gateway-run OAuth flow per provider would
  be provider code the gateway doesn't need.
- Persisting the whole harness home, and writing the first Kubernetes login
  into a ConfigMap: moved 2026-11-24 to
  [ADR 0049](0049-named-logins-share-a-live-store.md#alternatives).
- **Stop inspecting forwarded traffic.** It would lose refusal of hidden
  work, usage records and `diagnose`.

## Consequences and limits

- **A harness that signs in itself can read its own credential.** A misled
  agent could send it through any destination the gateway allows. The leak
  check sees only inspected traffic, and an encoded or split credential gets
  past it. A stolen sign-in works until the person revokes it.
- Whether a provider's terms allow a given mechanism is the choice of the
  person who configures it.
- On a forwarding route, workload headers choose the provider account. The
  acceptance rules "Provider credentials stay in the gateway" and "Workload
  headers cannot select another account" still hold for gateway-held
  credentials and for MCP, GitHub and destination routes.
- Removed 2026-11-24: two sessions of one login sharing a refreshing sign-in,
  and a refreshed login saved only when the harness exits, are decided in
  [ADR 0049](0049-named-logins-share-a-live-store.md#decision) (a live store)
  and its open revisit condition, whether a stock client re-reads a login
  another session refreshed.
- Codex tries WebSockets first and falls back after the gateway refuses each
  upgrade; see [WebSocket model traffic](../explanations/future-architecture/websocket-model-traffic.md).
- Copilot's `/chat/completions` models and unverified Business and Enterprise
  hosts: moved 2026-11-24 to
  [ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md#consequences-and-limits).
- Extends ADR 0002 and leaves ADR 0026 in place.

Revisit if a provider offers scoped, short-lived tokens a harness can request
per run, if the leak check proves too noisy or too weak, or when the gateway
gains streaming chat completions.

## Implementation

[Provider table](../../internal/endpoints/model/providers.go),
[ChatGPT backend](../../internal/endpoints/model/chatgpt_backend.go),
[sign-in relay](../../internal/endpoints/model/signin.go),
[leak guard](../../internal/gateway/leak.go),
[credential modes](../../internal/modelauth/auth.go),
[local routes](../../internal/gateway/docker/gateway.go).
Login storage: moved 2026-11-24 to the Implementation of
[ADR 0049](0049-named-logins-share-a-live-store.md#implementation).
