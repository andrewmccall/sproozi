# 0075: The gateway's own connections use the standard proxy variables

Status: accepted
Date: 2026-11-25

Replaces part of [ADR 0001](0001-mcp-capabilities-through-shared-gateway.md)
(the MCP upstream client ignores ambient proxy configuration) and of
[ADR 0069](0069-a-failed-chatgpt-refresh-is-remembered.md) (the refresh
client uses no ambient proxy). Related to
[ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md), whose
record of the home gateway's header wait was corrected on the same day.

## Problem and constraints

Some networks let nothing out except through an HTTP proxy. Neither gateway
could run there. Every client that carries a credential the gateway attached
was built to ignore `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`:

- Kubernetes gateway: the model, GitHub, package, egress, refresh and MCP
  clients cleared `Proxy` on a clone of `http.DefaultTransport`, and the client
  for the Kubernetes API on a workload's behalf set a `Proxy` function that
  chose none, because client-go otherwise reads the variables.
- Local gateway: the model and GitHub clients were bare `http.Transport`
  values, which have no proxy; the refresh, MCP and Kubernetes clients ignored
  the variables as above.

The stated reason was that an `HTTPS_PROXY` added to the gateway Pod by a
mutating webhook or a debugging edit must not route credentials elsewhere.
Meanwhile the Kubernetes gateway's own control-plane clients (TokenReview, the
controller-runtime client for the ledger and its leases, the authority watch
cache) already honoured the variables through client-go's default, so the rule
was never complete.

The two gateways also built their transports in different places and shapes,
so a rule about proxies had no single place to live.

Constraints:

- Every injected credential must stay inside TLS that the gateway verifies
  against its own roots, with or without a proxy.
- A redirect must never carry a credential to another host, and nothing may
  retry a request the provider may have received (ADRs 0001, 0028, 0069).
- The sandbox's `HTTPS_PROXY`, which points at the gateway, is a separate
  setting in the sandbox's own environment and does not change.
- The gateway's address-based behaviour is part of what operators rely on
  even where Sproozi has no check of its own: its Pod resolves names with the
  cluster's resolver and connects from its own address.

## Decision

**Both gateways' own outgoing connections use the standard proxy variables:**
`HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`, and their lower-case forms, with
Go's rules: upper case wins, loopback addresses and `localhost` are never
proxied, `NO_PROXY` takes names, domain suffixes, IP addresses and CIDR ranges.
This covers provider traffic (API key, sign-in token, ChatGPT backend), the
sign-in and account relays, the ChatGPT refresh, GitHub and App tokens,
packages, egress, MCP servers, Kubernetes reads on a workload's behalf, and
the Kubernetes gateway's control-plane clients. `sproozi init`'s provider
check takes the same path.

**One package builds every outgoing client.** `internal/gateway/upstream`
reads the variables by name when a client is built, chooses the proxy with
`golang.org/x/net/http/httpproxy` (the code `net/http` vendors for
`http.ProxyFromEnvironment`), and provides the transport
(`http.DefaultTransport`'s shape with the caller's TLS settings), the client
(timeout, redirects refused), the client-go client for the Kubernetes API, and
one shared client for the control plane. `TestOutgoingClientsAreBuiltOnlyHere`
fails when gateway code builds a transport, client or dialer, uses the default
client or transport, gives a transport a proxy or dial function, or has
client-go build its own client anywhere else, except for listed sites outside
the gateways' credentials, each with a reason and a count per form.

**The gateway fails closed on proxy settings it cannot honour exactly:**

- A variable that does not parse, or names a scheme other than `http` or
  `https`, stops the gateway at start-up with the variable's name and not its
  value. Go would otherwise drop it silently and connect directly. SOCKS is
  refused. So is a value Go reads as another proxy than the one written: Go
  reads again with `http://` in front a value that has no scheme and host, so
  an unescaped `#`, `/`, `?` or space in a password, or `http://` alone, would
  become a proxy whose host is `http:`. Special characters in a password must
  be percent-encoded.
- A plain `http://` request that the variables would send to a proxy fails.
  Go would write the whole request, credentials included, to the proxy.
  GitHub origins must be `https` too; the only plain-HTTP upstream left is a
  local loopback fixture, which is never proxied.
- The Kubernetes gateway refuses to start when a proxy is set and `NO_PROXY`
  does not exclude its in-cluster API host, and names the variable and the
  address to add. It does not exempt that host in code. It reads the host as
  client-go does and checks nothing when no proxy is set.
- A proxy the Kubernetes rest configuration already sets, as a kubeconfig's
  `proxy-url` does when the gateway runs out of cluster, is kept by both
  Kubernetes clients (the shared control-plane client and the client that
  reaches the API on a workload's behalf): it is the explicit, more specific
  setting. The environment rule applies only when the configuration sets none,
  and the start-up check then does not refuse on account of the kubeconfig's
  proxy.

**The effective proxy is shown, never its credentials.** Each gateway logs
`Outgoing proxy:` and the proxies' scheme, host and port, or that none is set,
at start-up. `sproozi service status` and `sproozi doctor` show the same for
the running local service, which takes its variables from the command that
started it. Proxy credentials (Basic, from the URL's user information, as Go
sends them) never appear in a log line, an audit record, a `diagnose` answer
or an error returned to a workload.

## Alternatives

- **Ignore the variables, as before.** Keeps every connection direct and
  keeps the gateway's resolver and address the ones operators see. It leaves
  the gateway unusable on networks that require a proxy, and it was already
  incomplete: the control-plane clients honoured the variables.
- **A named gateway setting instead of the ambient variables**, such as
  `SPROOZI_GATEWAY_UPSTREAM_PROXY` on Kubernetes and `gateway.upstreamProxy`
  locally. An explicit setting cannot be picked up by accident (from a
  mutating webhook, a shell profile, or a debugging proxy exported in the
  terminal that started the local service), and it can be validated and
  documented as Sproozi's own. It was not chosen: operators on proxied
  networks already set the standard variables for every other tool. The
  accidental cases are handled by refusing values the gateway cannot honour,
  logging and showing the effective proxy, and end-to-end TLS, which limits
  an unintended proxy to what "Tradeoffs and consequences" lists.
- **Per-route proxies** (a proxy for providers, another or none for GitHub,
  MCP or egress). More control, at the cost of a setting per route and more
  combinations to test. `NO_PROXY` covers the common need, which is to keep
  in-cluster and internal hosts direct.
- **Exempt the in-cluster Kubernetes API in code** rather than refusing to
  start. No step for the operator, but a rule the variables do not state.
- **Read the variables once per process with `http.ProxyFromEnvironment`.**
  It is what client-go does, but a test cannot change it, and the package
  could not refuse exactly the values it would use.

## Tradeoffs and consequences

In order of severity:

- **Name resolution and the connecting address move to the proxy.** Through
  a proxy the gateway looks up only the proxy's name; the proxy resolves each
  upstream with its own DNS and connects from its own address. An approved
  name can reach whatever it resolves to from the proxy's network, including
  hosts the gateway could not reach and the proxy host's metadata address.
  Sproozi has no check on the address it connects to, so nothing in Sproozi
  weakens, but any NetworkPolicy, firewall rule or address-based control an
  operator applies to the gateway sees only the proxy. The effective
  outgoing boundary is the proxy's own policy.
- **The proxy sees every destination and can deny any of them.** It learns
  the host, port, time and size of every provider, GitHub, package, egress,
  MCP and Kubernetes connection, and can block, delay or cut them. It cannot
  read or change their content while TLS is verified end to end, which it is
  for every client, against the client's own roots.
- **A TLS-inspecting proxy breaks every call, unless its CA is trusted, and
  then it reads every credential.** On Kubernetes the gateway trusts the
  image's roots and, on Linux, anything named by `SSL_CERT_FILE` or
  `SSL_CERT_DIR`. Locally on macOS Go verifies with the keychain, so a
  debugging proxy whose CA the user installed, and whose address is in the
  shell that started the service, receives API keys and sign-in tokens.
  Locally `gateway.providerCAFile` can also name an inspecting proxy's CA.
  Supporting inspecting proxies is not part of this decision.
- **Anyone who can set the gateway's environment can choose its proxy.** On
  Kubernetes that already requires editing the Deployment, which can also
  mount its Secrets; locally it is whoever starts the service. The local
  service takes its variables from the command that last started it, so a
  variable exported later has no effect until a restart, and two shells can
  disagree; `sproozi doctor` says when they do.
- **Proxy credentials are as exposed as the environment.** A password in the
  proxy URL is visible wherever the environment is: the Deployment's `env`
  unless it comes from a Secret, the process's environment, and in clear on
  the network to an `http://` proxy. Error strings carry the proxy's host and
  port, not its user information.
- **Configuration that worked can now stop the gateway.** A malformed proxy
  variable, a SOCKS proxy, a proxy without `NO_PROXY` for the Kubernetes API,
  or a plain-HTTP GitHub origin each fail at start-up, where before they were
  ignored.
- **An `https://` proxy is verified with each client's own roots.** A client
  with a private pool (a local `gateway.providerCAFile`, the local Kubernetes
  CA, the cluster CA) reaches its upstream through an `https://` proxy only
  when that pool also trusts the proxy's certificate; otherwise it fails
  closed before the CONNECT. `http://` proxies are unaffected.
- **A proxy's tunnel limits apply to model calls.** A non-streaming call
  sends nothing until the model finishes; a proxy that ends idle tunnels
  sooner than 4m50s ends the call, which ADR 0028 charges as `upstream_error`
  with an estimate. The 4m50s header wait still means the provider's headers:
  the CONNECT exchange has Go's own one-minute bound.
- **Retries and redirects do not change.** Redirects are refused on every
  credential-carrying client; a proxy's 407 or refusal of a CONNECT is an
  error with no response. Go retries only a request none of whose bytes were
  written, which a proxy cannot have forwarded.
- **The control-plane clients share one connection pool.** client-go shared
  one transport among them through its cache, which a proxy function turns
  off; the shared client keeps it to one, with no whole-call timeout, so the
  authority cache's watches are not cut.
- **Tests clear the variables**, so a developer's own `HTTPS_PROXY` never
  routes or changes them.

## Revisit conditions

- An operator needs a proxy for some routes and a different one, or none, for
  others that `NO_PROXY` cannot express.
- A proxy must authenticate with something other than Basic.
- A network requires a TLS-inspecting proxy. That needs its own decision,
  because the proxy would then read every injected credential.
- The gateway gains an address-based check of its own (for example refusing
  private or metadata addresses for egress). Such a check sees only the
  proxy's address, so it would need the proxy to enforce it or a rule that
  proxied routes skip it.
- Accidental proxies cause an incident: then the named setting this record
  rejected becomes the better choice.

## Links

- Implementation: `internal/gateway/upstream` (`NewTransport`,
  `NewKubernetesClient`, `NewControlPlaneClient`, `Check`, `CheckAPIHost`);
  `cmd/gateway/main.go` (start-up check, log line, shared control-plane
  client); `internal/session/home/compose.go` (`Open`, `provider`,
  `nativeServices`, `sandboxProxyEnvironment`); `internal/localsetup`
  (`CheckCredential`, `sproozi doctor`, `sproozi service status`)
- Tests: `internal/gateway/upstream` (the proxy rule, validation, an `https://`
  proxy, the one-place guard), `cmd/gateway/proxy_clients_test.go` and
  `internal/session/home/proxy_test.go` (every client through a local CONNECT
  proxy), `cmd/gateway/proxy_redaction_test.go`,
  `cmd/gateway/testdata/upstream_clients.txt`,
  `internal/session/home/testdata/upstream_clients.txt`,
  `cmd/gateway/environment_test.go`
- Reference: [Gateway environment](../reference/required-secrets-and-config.md#gateway-environment),
  [Gateway proxy settings](../reference/required-secrets-and-config.md#gateway-proxy-settings),
  [local installation](../reference/local-installation.md),
  [security hardening](../reference/security-hardening.md)
- Related: [ADR 0001](0001-mcp-capabilities-through-shared-gateway.md),
  [ADR 0028](0028-streamed-model-responses-and-estimated-interrupts.md),
  [ADR 0040](0040-sandboxes-reach-the-gateway-without-dns.md) (sandboxes,
  unchanged), [ADR 0069](0069-a-failed-chatgpt-refresh-is-remembered.md)
