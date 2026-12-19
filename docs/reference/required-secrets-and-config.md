# Required secrets and config

This page lists credentials and configuration for the Kubernetes deployment.
Gateway-held provider credentials stay in trusted cluster objects. Sandbox Pods
receive client configuration, public trust material and a gateway identity
token for the run, and, only when their AgentRuntime names one in
`clientConfig.signIn`, the harness's own sign-in.
[Install on Kubernetes](../guides/install-kubernetes.md) installs a release; step 7 of
[Install from a checkout](../guides/install-from-checkout.md#7-run-a-model-on-this-cluster)
adds the provider and GitHub credentials.

## Objects

| Name | Namespace | Kind | Used by | Required keys |
| --- | --- | --- | --- | --- |
| `model-gateway-credentials` | `sproozi-system` | `Secret` | model module in API-key or workload mode | Any of `openai-api-key`, `anthropic-api-key`, `openai-sign-in-token`, `anthropic-sign-in-token`, `copilot-sign-in-token`, each a single line; at most one per provider. Optional in workload mode |
| Harness sign-in Secret | `sproozi-agents` | `Secret` | sandboxes of an AgentRuntime with `clientConfig.signIn` | The key that runtime names, holding a credential the provider issued you |
| `model-gateway-chatgpt` | `sproozi-system` | `Secret` | model module in ChatGPT mode | `session.json` |
| `model-gateway-auth` | `sproozi-system` | `ConfigMap` | administrator auth selection (optional; default API-key mode) | `mode` |
| `sproozi-model-gateway-pricing` | `sproozi-system` | `ConfigMap` | shared gateway model module | `pricing.json` |
| `capability-proxy-github-app` | `sproozi-system` | `Secret` | shared gateway GitHub module | `app-id`, `installation-id`, `private-key.pem` (PKCS#1 or PKCS#8 RSA PEM) |
| `sproozi-egress-gateway-profiles` | `sproozi-system` | `ConfigMap` | shared gateway egress module | `profiles.json` |
| `sproozi-gateway-tls` | `sproozi-system` | `Secret` | shared gateway inspection certificate | `tls.crt`, `tls.key` |
| `sproozi-sandbox-trust` | `sproozi-agents` | immutable `ConfigMap` | sandbox clients | `ca-bundle.pem`, public CA only |

The install adds the `sproozi-` prefix to every object it creates, so the
ConfigMaps it ships are `sproozi-model-gateway-pricing`,
`sproozi-egress-gateway-profiles` and `sproozi-mcp-servers`. Objects the
administrator creates, such as `model-gateway-credentials` and
`capability-proxy-github-app`, keep the names in this table.

The shared gateway deployment mounts `sproozi-gateway-tls` and requires
`SPROOZI_GATEWAY_CERT_FILE` and `SPROOZI_GATEWAY_KEY_FILE` to point at the
mounted files. Inspection authorities come from enabled semantic modules and
egress profiles. Startup checks that the certificate covers every host.

Two optional environment variables set the gateway connection limits, a third
sizes its Go memory limit and a fourth bounds each model call. Each must be a whole number in its range, or
the gateway exits at startup with a message naming the variable. Because the
gateway Deployment uses the `Recreate` strategy, it stays down until you
correct the value:

| Variable | Default | Range | Limits |
| --- | --- | --- | --- |
| `SPROOZI_GATEWAY_MAX_CONNECTIONS` | 2048 | 1–4096 | TCP connections, CONNECT requests in progress and pending authority lookups |
| `SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION` | 16, or the connection limit if lower; the install leaves it unset | 1–128, and no more than the connection limit | Inspected connections held by one execution, so one run can't take the whole pool. The name says sessions, but it counts inspected connections, not user sessions |
| `SPROOZI_GATEWAY_MEMORY_LIMIT` | The container's `limits.memory`, filled by the install | At least 67108864 bytes (64Mi), checked even when `GOMEMLIMIT` is set | The gateway sets its Go memory limit to 90% of this value. An explicit `GOMEMLIMIT` takes precedence; with neither set, Go's own default applies |
| `SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS` | 1200 (20 minutes); the install leaves it unset | 1–3600 | The [model call deadline](../../GLOSSARY.md#model-call-deadline): how long one model call may stream, counted from when the gateway receives it. `AgentPolicy.spec.maxModelCallSeconds` can lower it for a policy's runs but not raise it. See [long model calls](../guides/model-provider-auth.md#long-model-calls) |

At startup the gateway logs the Go memory limit in effect and where it came
from: `Go memory limit is N bytes, from 90% of SPROOZI_GATEWAY_MEMORY_LIMIT=...`,
`... from GOMEMLIMIT=...`, or `Go memory limit is unlimited, from ...`.
An explicit `GOMEMLIMIT` must be a valid Go value: a byte count with an
optional `B`, `KiB`, `MiB`, `GiB` or `TiB` suffix, or `off`. Any other value
makes the Go runtime abort at startup, before Sproozi code runs, with
``fatal error: malformed GOMEMLIMIT; see `go doc runtime/debug.SetMemoryLimit` ``.

An invalid value names the variable and the range, for example
`SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS="x" must be an integer from 1 to 3600:
check the gateway Deployment environment`.

If the per-execution limit is larger than the connection limit, the gateway
exits with `SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION (N) must not exceed
SPROOZI_GATEWAY_MAX_CONNECTIONS (M): check the gateway Deployment environment`.

A streaming inspected connection measured about 150–160 KiB of heap and stack
across runs. The install budgets 256 KiB for each and allows one connection
per MiB of the gateway's memory limit, so the default 2048 connections take a
quarter of the 2Gi limit. The rest is headroom for model bodies, the gateway's
own heap and the garbage collector. Each model request in flight holds up to
about 2 MiB of request and response body data outside the connection budget,
plus allocation overhead at peak. Bodies over 1 MiB, which only a harness's own
sign-in may send, together hold at most 256 MiB. Lower the connection limit together with the memory limit; see
[concurrency and gateway capacity](security-hardening.md#concurrency-and-gateway-capacity).

After startup validation passes and the TLS listener on 8443 is bound, the
gateway opens a plain HTTP health port, 8081, for its readiness probe. It
serves only `GET /readyz`, which returns `ok`. A gateway with invalid
configuration exits and never becomes ready.

`SPROOZI_ENABLED_CAPABILITIES` selects installed modules as a comma-separated
list. The binary defaults to `kubernetes.read`; the demo Deployment explicitly
enables all implemented capabilities. Disabled model and GitHub modules need no
provider credentials. Enabling a module does not grant access. The run and
current policy must still permit every request.

The shared gateway writes newline-delimited, secret-free JSON audit events to
container stdout. Operators should collect that stream from the shared gateway
deployment; semantic gateway decisions are not silently discarded.

`MODEL_AUTH_MODE` selects `api_key` (default), `chatgpt` or `workload`. Each
provider uses one credential, in this order
([ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md)):

1. Its API key, `openai-api-key` or `anthropic-api-key`.
2. Its gateway-held sign-in token, `openai-sign-in-token` or
   `anthropic-sign-in-token` (environment `OPENAI_SIGN_IN_TOKEN`,
   `ANTHROPIC_SIGN_IN_TOKEN`), such as the output of `claude setup-token`. The
   gateway sends it as a bearer, adding Anthropic's OAuth beta header. Setting
   a key and a token for one provider is refused.
3. In `workload` mode, the harness's own sign-in, which the gateway forwards.
   That provider's signed-in hosts are then served too: `chatgpt.com` and
   `auth.openai.com` for OpenAI, `platform.claude.com` for Anthropic, and
   Copilot's `api.individual.githubcopilot.com`,
   `api.business.githubcopilot.com` and `api.enterprise.githubcopilot.com`
   with its `/copilot_internal/` and `/copilot/` account requests on
   `api.github.com`. The
   gateway certificate must cover them. Copilot has no API key: its hosts open
   in workload mode or with `copilot-sign-in-token`, a GitHub token the
   gateway attaches. A request with no credential is
   refused. The gateway holds each run's forwarded credential in memory until
   the run's maximum duration has passed, and refuses that credential on any
   other inspected route.

In `chatgpt` mode the OpenAI provider uses the gateway's ChatGPT plan sign-in.
Only the selected mode's credential Secret is required. ChatGPT credentials are
created through the local consent helper, not by copying a Codex login cache. See
[Model provider authentication](../guides/model-provider-auth.md) for the Kind
setup, token-only subscription budget and single-refresh-owner limitation. In
ChatGPT mode the gateway reads the ChatGPT credential Secret again at most every 10
seconds, so an administrator's replacement or removal of the Secret reaches
every model request that authorizes 10 seconds or more after it, without a
restart.

When a refresh of that sign-in fails, model requests that the stored access
token can no longer serve get a 503 `provider_auth_unavailable` whose message
names the cause. A refusal, a 400 or 401 whose `error` is `invalid_grant`, is
not tried again: an administrator must sign in again and load the new
credential into the Secret, which model requests use within 10 seconds. Any
other failure (no reply, a timeout, a redirect, any other status or an
unusable reply) is tried again by the first model request 10 seconds after
it. Each refresh step is bounded at 30 seconds, and no model request waits
past its own deadline.
See [ChatGPT sign-in failures](../guides/model-provider-auth.md#chatgpt-sign-in-failures).

Remote control needs no Secret and no gateway setting. A cluster offers it when
its executor's configuration sets
[`remoteControl`](cluster-executors.md#remote-control), which is off by
default, and the harness uses its own sign-in. The same configuration's
[`permissions`](cluster-executors.md#permissions) say what an agent with a
person's own sign-in may read of their account.

## Gateway environment

The gateway has no flags. Every setting is an environment variable, and this
table lists all of them. It is an index: the pages in the last column explain
a setting where one does. A variable the install does not set takes the
default shown. An empty value counts as unset. `cmd/gateway`'s tests keep this
table and the code's list of variables in step.

| Variable | Sets | Default | Release install | More |
| --- | --- | --- | --- | --- |
| `SPROOZI_ENABLED_CAPABILITIES` | The modules the gateway serves, comma-separated | `kubernetes.read` | Literal in `config/manager/gateway.yaml`: all five modules | [Objects](#objects) |
| `SPROOZI_GATEWAY_HOST` | The gateway's own name, lower-cased; its certificate must cover it | `sproozi-gateway.sproozi-system.svc` | Literal, the default | [Objects](#objects) |
| `SPROOZI_GATEWAY_CERT_FILE` | Path of the serving certificate | None; required | Literal `/var/run/sproozi-gateway/tls.crt`, from Secret `sproozi-gateway-tls` | [Objects](#objects) |
| `SPROOZI_GATEWAY_KEY_FILE` | Path of the serving certificate's key | None; required | Literal `/var/run/sproozi-gateway/tls.key`, from Secret `sproozi-gateway-tls` | [Objects](#objects) |
| `SPROOZI_GATEWAY_MAX_CONNECTIONS` | Connection limit | 2048 | Literal `2048` | [Objects](#objects) |
| `SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION` | Inspected connections one execution may hold | 16, or the connection limit if lower | Not set by the install | [Objects](#objects) |
| `SPROOZI_GATEWAY_MAX_MODEL_CALL_SECONDS` | Longest one model call may stream, in seconds | 1200 | Not set by the install | [Objects](#objects), [Model call deadline](agentpolicy.md#model-call-deadline) |
| `SPROOZI_GATEWAY_MEMORY_LIMIT` | The container memory limit in bytes, from which the Go memory limit is derived | None | Container `limits.memory` through `resourceFieldRef` | [Objects](#objects) |
| `GOMEMLIMIT` | An explicit Go memory limit that takes precedence over the derived one | None | Not set by the install | [Objects](#objects) |
| `BUDGET_LEDGER_RETENTION` | How long a settled ledger of a deleted run is kept, as a Go duration | `168h` | Not set by the install | [State and deployment controls](#state-and-deployment-controls), [BudgetLedger](budgetledger.md) |
| `BUDGET_NAMESPACE` | Namespace of the budget ledgers | `sproozi-system` | Literal, the default | [State and deployment controls](#state-and-deployment-controls), [BudgetLedger](budgetledger.md) |
| `CREDENTIAL_NAMESPACE` | Namespace of the ChatGPT sign-in Secret, read in `chatgpt` mode | `sproozi-system` | Not set by the install | [State and deployment controls](#state-and-deployment-controls) |
| `AGENT_NAMESPACE` | Namespace of the AgentRuns the gateway authenticates | `sproozi-agents` | Literal, the default | [Objects](#objects) |
| `EGRESS_PROFILES_PATH` | Path of the egress profiles, read only with `network.egress` | `/etc/sproozi/egress/profiles.json` | Literal, the default, from ConfigMap `sproozi-egress-gateway-profiles` key `profiles.json` | [Egress profile format](#egress-profile-format) |
| `MCP_SERVERS_PATH` | Path of the remote MCP registry | None, which gives an empty registry | Literal `/etc/sproozi/mcp/servers.json`, from ConfigMap `sproozi-mcp-servers` key `servers.json` | [Remote MCP registration](#remote-mcp-registration), [Configured MCP](configured-mcp.md) |
| `MODEL_PRICING_PATH` | Path of the model pricing table, read only with `model.inference` | `/etc/sproozi/model/pricing.json` | Literal, the default, from ConfigMap `sproozi-model-gateway-pricing` key `pricing.json` | [Model pricing format](#model-pricing-format) |
| `MODEL_AUTH_MODE` | How the model module authenticates: `api_key`, `chatgpt` or `workload` | `api_key` | ConfigMap `model-gateway-auth` key `mode`, optional | [Model provider authentication](../guides/model-provider-auth.md) |
| `OPENAI_API_KEY` | The gateway-held OpenAI API key | None | Secret `model-gateway-credentials` key `openai-api-key`, optional | [Model provider authentication](../guides/model-provider-auth.md) |
| `ANTHROPIC_API_KEY` | The gateway-held Anthropic API key | None | Secret `model-gateway-credentials` key `anthropic-api-key`, optional | [Model provider authentication](../guides/model-provider-auth.md) |
| `OPENAI_SIGN_IN_TOKEN` | A gateway-held OpenAI sign-in token | None | Secret `model-gateway-credentials` key `openai-sign-in-token`, optional | [Objects](#objects) |
| `ANTHROPIC_SIGN_IN_TOKEN` | A gateway-held Anthropic sign-in token | None | Secret `model-gateway-credentials` key `anthropic-sign-in-token`, optional | [Objects](#objects) |
| `COPILOT_SIGN_IN_TOKEN` | A gateway-held GitHub token for Copilot's hosts | None | Secret `model-gateway-credentials` key `copilot-sign-in-token`, optional | [Objects](#objects) |
| `OPENAI_UPSTREAM_URL` | Origin the OpenAI routes forward to, a bare `https` origin; read only with `model.inference` | `https://api.openai.com` | Not set by the install | [Security hardening](security-hardening.md#model-budgets-are-not-hard-spending-ceilings) |
| `ANTHROPIC_UPSTREAM_URL` | Origin the Anthropic routes forward to, a bare `https` origin; read only with `model.inference` | `https://api.anthropic.com` | Not set by the install | [Security hardening](security-hardening.md#model-budgets-are-not-hard-spending-ceilings) |
| `GITHUB_APP_ID` | The GitHub App's ID; required with `github.pull_request` | None | Secret `capability-proxy-github-app` key `app-id`, optional | [Objects](#objects) |
| `GITHUB_APP_INSTALLATION_ID` | The GitHub App's installation ID; required with `github.pull_request` | None | Secret `capability-proxy-github-app` key `installation-id`, optional | [Objects](#objects) |
| `GITHUB_APP_PRIVATE_KEY_PATH` | Path of the GitHub App's private key; required with `github.pull_request` | None | Literal `/var/run/secrets/sproozi/github-app/private-key.pem`, from Secret `capability-proxy-github-app` key `private-key.pem` | [Objects](#objects) |
| `GIT_BASE_URL` | Upstream for git smart HTTP in the pull request module; an `https` URL with a host and no user information, query or fragment, or the gateway doesn't start; one trailing `/` is dropped | `https://github.com` | Not set by the install | None |
| `API_BASE_URL` | Upstream for the GitHub REST and GraphQL API in the pull request module; an `https` URL with a host and no user information, query or fragment, or the gateway doesn't start; one trailing `/` is dropped. A path is allowed, such as GitHub Enterprise Server's `/api/v3` | `https://api.github.com` | Not set by the install | None |
| `MODEL_DIAGNOSTICS` | When exactly `true`, writes bounded provider-error records to stderr, apart from the audit stream. They hold the provider's own message, which a sandbox doesn't get under a [gateway-held credential](../guides/model-provider-auth.md#provider-errors) | Off | Not set by the install | None |
| `HTTPS_PROXY` | Proxy for every outgoing `https` connection the gateway makes, its own and on a workload's behalf; `https_proxy` when this is empty. An `http` or `https` URL, user information allowed; anything else, SOCKS included, stops the gateway | None; outgoing connections are direct | Not set by the install | [Gateway proxy settings](#gateway-proxy-settings) |
| `HTTP_PROXY` | Proxy for outgoing plain `http` connections; `http_proxy` when this is empty. The gateway never sends a plain-HTTP request through a proxy: such a request fails | None | Not set by the install | [Gateway proxy settings](#gateway-proxy-settings) |
| `NO_PROXY` | Hosts, domain suffixes, addresses and CIDR ranges the gateway reaches directly; `no_proxy` when this is empty. With a proxy set it must exclude the Kubernetes API's address | None | Not set by the install | [Gateway proxy settings](#gateway-proxy-settings) |

## Gateway request bodies

The gateway accepts a request body with a `Content-Length` or sent chunked,
which git uses for a push larger than its 1 MiB `http.postBuffer`. It refuses
a request that declares trailers, and Go answers any transfer coding other
than `chunked` with 501. Headers that belong to the connection, and any the
client's `Connection` header names, are not forwarded
([ADR 0090](../adr/0090-inspected-requests-accept-chunked-bodies.md)).

| Route | Request body limit |
| --- | --- |
| Model routes | 1 MiB, before and after decoding, or 16 MiB when the harness uses its own sign-in; a larger body gets 413 |
| Sign-in and account relay | 64 KiB; a GET sends none upstream |
| Named MCP and the control connection | 64 KiB |
| GitHub pull request create and GraphQL | 1 MiB |
| git push | 64 KiB of ref commands; the pack is streamed |
| git fetch | Streamed |
| Egress destination | Streamed |
| Kubernetes read, git discovery, packages | None sent upstream |

A streamed body, such as a git pack or an upload to an egress destination,
passes through without being held in memory. It is bounded by time, not
bytes: the request must finish before its deadline, at most about 290 seconds
after its connection opened (see
[Kubernetes read scope](permissions-and-capabilities.md#kubernetes-read-scope)).

The gateway refuses each request form it doesn't serve with 403
`unsupported inspected request: ...`, naming the Host header that doesn't
match the CONNECT target, an absolute request target, CONNECT inside an
inspected connection, a protocol upgrade or declared trailers. The one upgrade
it serves is the WebSocket of Codex's
[remote control](session-commands.md#remote-control), while that is on. The refusal is
recorded, so `sproozi diagnose` shows it.

## Gateway name lookups

Through a proxy the gateway looks up only the proxy's name; the proxy resolves
each upstream itself. Without one, the Kubernetes gateway looks up a provider's host name itself, with Go's
resolver and its Pod's `resolv.conf`, whenever it opens a new connection to
that provider. A connection left idle is kept for up to 90 seconds, and a call
that finds one free needs no lookup. A provider that speaks HTTP/2 carries
concurrent calls on one connection; without HTTP/2 the gateway keeps at most
two idle connections per host, so a call beyond those opens a new connection
and looks the name up.

The install sets these resolver options on the `sproozi-gateway` Pod's
`dnsConfig` and leaves `ndots`, the search list and the nameserver to the
cluster:

| Option | Install value | Kubernetes default | Effect |
| --- | --- | --- | --- |
| `timeout` | `1` | 5 | How long one query waits for its reply. A lost query or reply delays the call by this much. |
| `attempts` | `3` | 2 | How many queries the resolver sends for each name before it gives up on that name. |

Each attempt is a new query with its own deadline, so a reply later than a
second is never read. Each name the resolver asks therefore takes at most 3
seconds. With the default `ndots:5` and three search domains, a lookup of a
name with fewer than five dots, such as `api.anthropic.com`, asks up to four
names in turn and fails after at most 12 seconds. When every attempt for the
name that would have answered is lost, the resolver goes on to the name as
written, which the cluster's DNS forwards to public DNS, and the call fails
with `no such host` rather than a timeout.

The cost: a cluster DNS that steadily answers more slowly than a second now
fails lookups that the default five seconds let succeed. A DNS server without
a cache that answers every name after 1.2 seconds failed a lookup after 12
seconds, where the defaults succeeded in 3.6 seconds; one that answers only
forwarded names after 1.2 seconds failed `api.anthropic.com` after 3 seconds.
A CoreDNS that caches the late answer may answer a later attempt in time; that
was not measured. If model calls fail with lookup timeouts on your cluster,
raise `timeout` with a patch of the gateway Deployment in your kustomize
overlay over `config/install`. The patch replaces the whole option list, so
list both options:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: sproozi-gateway
  namespace: sproozi-system
spec:
  template:
    spec:
      dnsConfig:
        options:
        - name: timeout
          value: "3"
        - name: attempts
          value: "3"
```

Don't lower `ndots`; see
[security hardening](security-hardening.md#protect-transport-and-identities).
The Docker gateway's model connections give up on a dial, lookup included,
after 30 seconds, as the Kubernetes gateway's do, and use the host's resolver,
which Sproozi doesn't configure.

## Gateway proxy settings

Every outgoing connection of the gateway uses `HTTPS_PROXY`, `HTTP_PROXY` and
`NO_PROXY`, or their lower-case forms, by Go's rules
([ADR 0075](../adr/0075-gateway-connections-use-the-standard-proxy-variables.md)):
model providers and their sign-in and account relays, the ChatGPT refresh,
GitHub and its App tokens, packages, egress destinations, MCP servers,
Kubernetes reads on a workload's behalf, and the gateway's own clients for the
cluster's API server (the TokenReview that authenticates each sandbox, the
budget ledger and its leases, and the authority watch cache), which share one
connection pool. Upper case wins; loopback addresses and `localhost` never use
the proxy; `NO_PROXY` takes host names, domain suffixes such as `.svc`, IP
addresses and CIDR ranges. The Docker gateway follows the same rules with the
environment of the command that started the local service; see
[local installation](local-installation.md).

At start-up the gateway logs the proxies by scheme, host and port, never user
information:

```text
Outgoing proxy: HTTPS_PROXY http://proxy.corp.example:3128, HTTP_PROXY unset, NO_PROXY 10.96.0.0/12,.svc,.cluster.local
Outgoing proxy: no proxy (HTTPS_PROXY and HTTP_PROXY are unset)
```

It does not start when a value can't be used exactly, naming the variable and
never its value:

| Value | Message |
| --- | --- |
| Not a URL Go can read, such as one with a bad `%` escape | `HTTPS_PROXY is not a URL Go can use as a proxy; Go would ignore it and connect directly. Set it to http://HOST:PORT or https://HOST:PORT, with any special character in a password (such as # / ? or a space) percent-encoded (%23, %2F, %3F, %20)` |
| A URL Go reads as a proxy other than the one written: a password with an unescaped `#`, `/`, `?` or space, `http://` alone, a bad port, a value with no host | `HTTPS_PROXY is not a proxy URL, and Go would not use it as written: it would read it as a proxy with no host or at a different address, not connect directly, so every proxied call would fail.` and the same advice |
| A scheme other than `http` or `https`, SOCKS included | `HTTPS_PROXY names a "socks5" proxy; only http and https proxies are supported` |
| A proxy set for `https` that `NO_PROXY` does not bypass for the API server | `HTTPS_PROXY is set and NO_PROXY does not exclude the Kubernetes API at https://10.96.0.1:443: add 10.96.0.1, or the cluster's service address range, to NO_PROXY` |

A value without a scheme is read as `http://`, as Go reads it. A plain
`http://` request that the variables would send through a proxy fails instead
of going out; every credential-carrying upstream is `https`, so this affects
none of them. A proxy that needs a password takes it in the URL's user
information and receives it as Basic `Proxy-Authorization`; it never appears
in a log line, an audit record, a `diagnose` answer or an error a workload
sees. Store such a value in a Secret and set the variable with `valueFrom`.

Set `NO_PROXY` to the Kubernetes API's address or the cluster's service range,
and to `.svc,.cluster.local` when MCP servers or egress destinations are
in-cluster Services: the proxy cannot resolve cluster names. A `proxy-url` in
the kubeconfig the gateway uses out of cluster takes precedence for the
clients that reach the Kubernetes API, and the check above then passes.

TLS is verified end to end against each client's own roots, inside the proxy's
tunnel. An `https://` proxy's own certificate is verified with the same roots,
so a client with a private pool, such as the Kubernetes clients with the
cluster CA, reaches its upstream through an `https://` proxy only when that
pool also trusts the proxy; otherwise the call fails before the `CONNECT`. A
TLS-inspecting proxy fails every call unless its CA is trusted, and then reads
every credential the gateway sends; it is not supported. What a proxy does and
doesn't see is in [security hardening](security-hardening.md#outgoing-proxy).

## Controller flags

| Flag | Default | Effect |
| --- | --- | --- |
| `--max-active-runs` | `0` (no limit) | The most AgentRuns that can be `Admitted` or `Running` at once across the cluster. A negative value stops the controller at startup. |

The default install leaves `--max-active-runs` unset. Per-policy caps use
[`AgentPolicy.spec.maxActiveRuns`](agentpolicy.md#concurrent-runs).
[Limit concurrent runs](../guides/install-from-checkout.md#limit-concurrent-runs)
shows how to set the flag.

## Egress profile format

`profiles.json` maps a profile name to exact inspected HTTPS combinations of
scheme, host and port. Ports are exact and may differ from 443; plaintext HTTP
is rejected at startup. Adding a profile creates its route, but the template and
live policy must both select it. The TLS certificate must include each profile
host:


```json
{
  "go-modules": [
    { "scheme": "https", "host": "proxy.golang.org", "port": 443 },
    { "scheme": "https", "host": "sum.golang.org", "port": 443 }
  ]
}
```

A profile cannot reach an address that a built-in service or a registered
remote MCP server owns, such as `pypi.org`, `api.github.com` or
`api.openai.com`, even when that capability is disabled. Such a destination
creates no route. The gateway still starts, and logs `Created no egress route
for pypi.org:443 in egress profile "pypi": only capability packages.install
reaches it; grant that capability and remove the destination from the profile`.

The gateway inspects at most 64 distinct host names. Its own host, the hosts of
its enabled capabilities and every distinct profile host count toward that
limit. Two ports on one host count once, and a destination at a registered
remote MCP server's address does not count. With every capability enabled and
an API key for one model provider, 57 profile hosts remain; a second provider,
or workload or sign-in model credentials, inspect more provider hosts and leave
fewer. Beyond the limit the gateway exits at startup with `the gateway inspects
at most 64 hosts, but this configuration needs N, M of them destination hosts
in key profiles.json of ConfigMap sproozi-system/sproozi-egress-gateway-profiles:
list at most K destination hosts there`, and stays down until you remove
profile hosts.

## Local vs. home-ops usage

- the local demo creates Secrets from gitignored `.local/demo.env`; no credentials are checked into the example bundle
- the `home-ops` path should keep the Secrets in **SOPS-managed GitOps manifests**

That static-secret guidance does not apply to the rotating ChatGPT credential:
do not continuously reconcile its live Secret from a stale bootstrap file or
SOPS manifest. The trusted gateway owns token replacements after deployment.

Never mount these credentials directly into sandbox workloads.

## Model pricing format

When `model.inference` is enabled, the shared gateway loads `MODEL_PRICING_PATH` at startup (default
`/etc/sproozi/model/pricing.json`). Startup fails closed if the file is absent,
malformed, empty, or contains non-positive prices. Model inference under a
positive `budgets[model.inference].maxCostMicros` requires an exact model row with
positive input, cached-input and output rates before OpenAI API-key or Anthropic
inference. OpenAI selects the standard `default` service tier and refuses explicit
nondefault tiers under that cap. Token-only API-key requests and model discovery
do not require a price row. Unknown consumed categories can still fail settlement
after provider work. Under a cost cap, Anthropic usage in a category with no
rate, such as `cacheWrite5mMicrosPerMillionTokens` or
`cacheWrite1hMicrosPerMillionTokens` for cache writes, is charged the call's
whole reservation, whether the call completes, is interrupted after the
stream reported it, or is an unbounded call that the gateway then cuts
([ADR 0081](../adr/0081-usage-a-models-price-cannot-price-is-never-free.md)). Carry both cache-write rates for any model used with
prompt caching. This table does not price all non-token provider charges or
establish a hard spending ceiling.

Prices are integer millionths of a US dollar per million tokens:

```json
{
  "models": {
    "gpt-6.1-sol": {
      "inputMicrosPerMillionTokens": 2000000,
      "cachedInputMicrosPerMillionTokens": 100000,
      "outputMicrosPerMillionTokens": 10000000
    }
  }
}
```

The example uses illustrative administrator-supplied rates. The installed table
prices `gpt-6.1-sol`, `gpt-5.3-codex` and the Claude Code example model
`claude-sonnet-5-5`. The Anthropic row uses Anthropic's published list
price for Claude Sonnet 5.5 (USD 2 input and USD 10 output per million tokens,
cache reads at 0.05 times, five-minute cache writes at 1.25 times and one-hour
cache writes at 2 times the input rate). Review the checked-in table against provider pricing when selecting a model. It does not model every
billing tier or surcharge. ChatGPT mode uses token-only budgets rather than API
dollar prices. Model admission can underestimate total consumption; see
[security hardening](security-hardening.md).

## State and deployment controls

The deployed gateway keeps its budget ledgers as
[BudgetLedger](budgetledger.md) resources in `sproozi-system`, selected by
`BUDGET_NAMESPACE` (default `sproozi-system`). The gateway's
`sproozi-shared-gateway-budget` Role grants `get`, `list`, `create`, `update`
and `delete` on `budgetledgers` there and on nothing else, so the gateway
cannot rewrite the configuration ConfigMaps beside them. It lists them to settle expired [leases](../../GLOSSARY.md#lease) every minute,
and every hour deletes a settled ledger whose AgentRun is gone and which has
not been written for `BUDGET_LEDGER_RETENTION` (a Go duration, default `168h`; the gateway refuses to start with less than `1h`).
If you change `BUDGET_NAMESPACE`, create that Role and its RoleBinding in the new
namespace. The rotating ChatGPT credential stays in `sproozi-system`, selected
by `CREDENTIAL_NAMESPACE`.

Transport, GitHub protection, state retention and trusted-service restrictions
are documented in [security hardening](security-hardening.md).

## Remote MCP registration

The gateway mounts the `sproozi-mcp-servers` ConfigMap and reads its `servers.json` through
`MCP_SERVERS_PATH`. An empty registry enables no remote providers. Provider tokens
are optional Secret files mounted under `/var/run/secrets/sproozi/mcp` only in the
gateway; registry entries reference
their paths with `bearerTokenFile`. Restart after changing either registrations or
tokens. See [configured MCP capabilities](configured-mcp.md) for the format,
policy predicates and client preparation.


## Optional persistent orchestration

[Run a persistent Hermes assistant on Kubernetes](../guides/hermes-orchestration.md) prepares the private task
service and trusted persistent assistant. These credentials stay outside sandbox Pods:

| Object | Namespace | Purpose |
| --- | --- | --- |
| `sproozi-task-token` Secret | `sproozi-system` | Task service bearer token, `token` key |
| `sproozi-task-tls` Secret | `sproozi-system` | Task server TLS certificate and key |
| `sproozi-tasks` immutable ConfigMap | `sproozi-system` | Fixed principal and workflow map, `tasks.json` |
| `hermes-coordinator` Secret | `sproozi-coordinators` | Separate model key, native API key and the `task-token` key: the task service token, or the cluster executor's work token in [Hermes with cluster work](../guides/retained-work-kubernetes.md) |
| `hermes-task-trust` ConfigMap | `sproozi-coordinators` | Normal roots plus public task-service CA, `ca-bundle.pem` |
| `hermes-config` immutable ConfigMap | `sproozi-coordinators` | Reviewed native model, platform and MCP configuration |

Changing service credentials or native environment configuration requires
restarting the affected Deployment. The stock persistent assistant keeps writable native
state in its PVC; the task service keeps no separate persistent ledger.
