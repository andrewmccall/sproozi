# Configured MCP capabilities

Approved remote MCP servers can supply tools through configuration, with no
Go code: register the server in the gateway, allow selected tools in policy,
and grant `mcp.<server>` to a run. Sproozi discovers the server's input
schemas; you add any argument restrictions. [ADR
0001](../adr/0001-mcp-capabilities-through-shared-gateway.md) records why
registration uses the shared gateway and named run grants.

| Where | Harnesses that get the servers | Configured in |
| --- | --- | --- |
| Kubernetes AgentRuns | Every [harness selector](harnesses.md#harness-selectors) | The gateway's registry ConfigMap, the AgentPolicy and the AgentRun. |
| Local sessions (`sproozi run`) | Codex, Claude Code and Copilot | `config.json`; see [local sessions](#local-sessions). |
| Sessions on a cluster executor | Codex, Claude Code and Copilot | The executor's allowances and the cluster's policy. |

A cluster executor runs sessions of the one managed harness it is configured
for, including sessions moved to it from this machine, and they get its named
servers; it starts tasks and interactive sessions itself only for Codex and
Claude Code ([cluster executors](harnesses.md#managed-interactive-sessions)).

This path enforces the [Protocol tier](../../GLOSSARY.md#protocol-tier).
Tool names, descriptions and schemas cannot establish read-only behaviour or
service semantics. A reviewed server, restricted provider credential and
upstream-native controls must support claims about the actual operation. The
native [Kubernetes MCP tool](kubernetes-mcp.md) enforces the
[Semantic tier](../../GLOSSARY.md#semantic-tier) through its own handler. The
[MCP tools specification](https://modelcontextprotocol.io/specification/2025-11-25/server/tools)
also treats tool annotations as untrusted unless the server is trusted.

[`examples/mcp`](../../examples/mcp/agentpolicy.yaml) is a complete working
example for the public DeepWiki server (no credential): its registry, policy,
template, a Codex runtime with a neutral prompt, and a run.

"Adding" a server means one of three things. A contribution adds an example
directory under `examples/` for review; `make verify-mcp` checks it, and it is
never installed. An installation registers the server in its own gateway
registry, the `sproozi-mcp-servers` ConfigMap, which ships empty
(`config/manager/mcp-servers.yaml`) and is never edited in this repository.
This machine registers it in its own `config.json`; see
[local sessions](#local-sessions).

## Find a server's tools

Policy names tools exactly, so start from what the server offers. From a
machine that may reach the server:

```sh
python3 hack/mcp-tools.py https://mcp.deepwiki.com/mcp
```

It prints each tool and its arguments (`?` marks optional ones);
`--bearer-token-file FILE` adds a credential and `--json` prints the schemas.
The listing grants nothing. DeepWiki offers `read_wiki_structure(repoName)`,
`read_wiki_contents(repoName)` and `ask_wiki_question(repoName, question)`.

Use the URL the provider publishes for MCP. The gateway needs one that speaks
the Streamable HTTP transport; a URL that serves only the older HTTP+SSE
transport passes every offline check but fails at the gateway.
`mcp-tools.py` tells you which one a URL speaks.

Two live checks catch what the offline checks cannot. `--policy` compares your
policy's tools and arguments with the server's, reports unknown tools,
unknown arguments, argument types that differ and required arguments the
policy forbids, and exits 1 on
any mismatch. It also warns about an approved tool with a `url` argument (see
below). The Go test lists the tools with the gateway's own MCP client and
checks that the gateway accepts each tool's input schema:

```sh
python3 hack/mcp-tools.py https://mcp.deepwiki.com/mcp --policy examples/mcp/agentpolicy.yaml
SPROOZI_MCP_LIVE_URL=https://mcp.deepwiki.com/mcp \
  go test ./internal/endpoints/mcp -run TestLiveServerToolsCompile -v
```

A 5xx from the server, such as `Internal Server Error` during `initialize`, is
the server's own failure, not an incompatibility; run the check again.

Approve only tools whose effect you would accept from any run. Leave out tools
that write, and tools that fetch an arbitrary URL, such as GitMCP's
`fetch_generic_url_content`: the provider fetches it, so the URL is outside
Sproozi's [Destination tier](../../GLOSSARY.md#destination-tier) policy.

## Register the provider

The gateway reads `servers.json` from its `sproozi-mcp-servers` ConfigMap in
`sproozi-system` at startup. The source tree calls it `mcp-servers`: the
installation adds `sproozi-` to the start of every object name it creates. The installed registry is empty. A
registry naming two servers, one with a credential, looks like this:

```json
{
  "servers": {
    "deepwiki": {
      "url": "https://mcp.deepwiki.com/mcp"
    },
    "inventory": {
      "url": "https://inventory.example.com/mcp",
      "bearerTokenFile": "/var/run/secrets/sproozi/mcp/inventory/token"
    }
  }
}
```

Each server takes `url` and optional `bearerTokenFile`, and nothing else.
Names are DNS labels: 1 to 63 lowercase letters, digits and hyphens.
`sproozi` is reserved for the [control connection](sproozi-integration.md).
URLs must be exact HTTPS endpoints, without user info, query parameters or
fragments. Host names are lower-cased, internationalized names converted to
their ASCII form and the port made explicit before the gateway reserves the
server's [provider authority](../../GLOSSARY.md#provider-authority). When a server needs a credential, mount a
Secret file under `/var/run/secrets/sproozi/mcp` **only in the gateway** and
name it with `bearerTokenFile`. Files and symlinks must stay within that
mount; the registry cannot read other gateway credentials or set headers.

A run also needs a model. The release quickstart's gateway enables only
`kubernetes.read`, so first give it the model module and its credential, and
cover the model's host in its certificate:

```sh
kubectl -n sproozi-system create secret generic model-gateway-credentials \
  --from-file=openai-api-key=/path/to/openai-api-key
kubectl -n sproozi-system patch deployment sproozi-certificates --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--dns=api.openai.com"}]'
kubectl -n sproozi-system set env deployment/sproozi-gateway \
  SPROOZI_ENABLED_CAPABILITIES=kubernetes.read,model.inference
```

[Required secrets and config](required-secrets-and-config.md) lists the model
credentials and modes, and [gateway certificates](gateway-certificates.md#self-managed-ca)
the certificate names. Then replace the registry and restart the gateway,
which reads the registry and credentials only at startup. The ConfigMap holds
one `servers.json`, so it replaces every server registered before: put all the
servers you want in one file first, and use it in place of
`examples/mcp/servers.json` below.

```sh
kubectl -n sproozi-system create configmap sproozi-mcp-servers \
  --from-file=servers.json=examples/mcp/servers.json --dry-run=client -o yaml |
  kubectl apply --server-side --force-conflicts --field-manager=sproozi-admin -f -
kubectl -n sproozi-system rollout restart deployment/sproozi-gateway
kubectl -n sproozi-system rollout status deployment/sproozi-gateway
```

If you deploy from files kept in Git ([GitOps](../../GLOSSARY.md#gitops)),
change the ConfigMap in your own copy of the install files instead, for example
in an [overlay](../../GLOSSARY.md#overlay), and restart the gateway the same
way. For a credential, also add the Secret volume and mount to
the `sproozi-gateway` Deployment. Policy changes need no restart. The provider
uses ordinary system TLS trust; a private CA needs a gateway image or trust
store that includes it. The workload receives only the gateway URL and its run
identity. Registered provider authorities are reserved against
[Destination-tier fallback](../../GLOSSARY.md#destination-tier), so an egress
profile cannot bypass a denied MCP call by reaching the provider directly.

## Select tools and add scope

The same capability name appears in policy and the immutable run request:

```yaml
# AgentPolicy.spec fragment
allowedCapabilities: [mcp.deepwiki]
mcpServers:
  deepwiki:
    tools:
      ask_wiki_question:
        arguments:
          type: object
          required: [repoName, question]
          properties:
            repoName:
              const: modelcontextprotocol/go-sdk
budgets:
  mcp.deepwiki:
    maxUnits: 10
```

```yaml
# AgentRun.spec fragment
capabilities: [mcp.deepwiki]
```

`tools` is an explicit default-deny map. `search: {}` allows the discovered
tool's input contract without an additional restriction; a tool with no
arguments, including one whose schema is a bare `{"type": "object"}`, is
approved the same way, as `{}`. Give every free-text argument at least a
`maxLength`. `arguments` adds JSON
Schema restrictions: `const`, `enum`, `pattern`, numeric bounds and object or
array rules can restrict tenants, repositories, namespaces or other tool inputs.
Use `required` when an argument must be present. These predicates constrain the
request; they do not verify a server's interpretation of it.

Discovery preserves the provider's input schema and describes additional policy
restrictions in the tool description. Before forwarding a call, the gateway
validates both independently. A policy restriction cannot weaken the provider
schema or change its dialect. Draft 2020-12 and draft-07 are supported. Schemas are bounded to 32 KiB, 256 schema nodes and 4096 expanded
evaluation nodes. Acyclic local JSON Pointer references are supported; external
or cyclic references, dynamic references, anchors and nested resource IDs are
rejected. Policy restrictions also reject unknown keywords, format assertions
and vocabulary extensions. Defaults never supply missing arguments. Duplicate
JSON keys and numbers that change decimal meaning during float64 decoding are
rejected.

Draft-07 ignores every keyword beside `$ref`, so a draft-07 policy restriction
written there is refused, at any depth. Annotations such as `description`, and
`definitions`, may stand beside it. Wrap the reference and the restriction in
`allOf`, or use draft 2020-12, which applies both:

```yaml
repo:
  allOf:
    - $ref: "#/definitions/name"
    - const: org/app
```

Each dialect also ignores keywords that belong to the other, keywords whose
partner is missing and keywords without a value. The gateway does not check the
content keywords. A policy restriction written in one of these ways is refused,
at any depth. The `$schema` at the root of `arguments` sets the dialect for all
of it; without one it is draft 2020-12.

| Dialect | Refused keyword | Write instead |
| --- | --- | --- |
| Draft 2020-12 | `dependencies` | `dependentRequired` for lists of names, `dependentSchemas` for schemas |
| Draft 2020-12 | `items` as a list | `prefixItems` |
| Draft 2020-12 | `additionalItems` | `items`, which applies to the items after `prefixItems` |
| Draft-07 | `dependentRequired`, `dependentSchemas` | `dependencies` |
| Draft-07 | `prefixItems` | `items` as a list, with `additionalItems` for later items |
| Draft-07 | `additionalItems` without a list in `items` | `items` as a list, or only `items`, which applies to every item |
| Both | `contentEncoding`, `contentMediaType` | `pattern` |
| Both | `minContains` or `maxContains` without `contains` | Add the `contains` it counts |
| Both | `then` or `else` without `if` | Add the `if` it depends on |
| Both | Any keyword with a null or empty string value, such as a blank `enum:` in YAML; `const` and annotations may have one | Give it a value or remove it |

A blank keyword is refused only if it reaches the cluster. `kubectl apply`
without `--server-side` removes null values before they are stored, so a blank
`enum:` under `repo` is stored as `repo: {}` and a blank `arguments:` as no
restriction at all. Both allow every value and neither is reported. Apply
policies with `kubectl apply --server-side`, which keeps a blank keyword for
Sproozi to refuse and rejects a blank `arguments:`. To see what is stored, run
`kubectl get agentpolicy NAME -o yaml`.

Earlier versions accepted these policies, and a restriction beside a draft-07
`$ref`, and dropped the restriction. An AgentPolicy stored with one now fails
closed: new runs that request the capability are denied at admission, and the
gateway refuses every request of a running one to that server, both with the
message below.

These refusals apply only to the `arguments` you write in a policy. A server's
own tool schema may use such keywords: its tools stay available, the agent
receives the schema unchanged, and the gateway does not enforce those keywords
before it forwards a call. If you rely on one, restate it in `arguments`.

Every request reloads authorization through the shared proxy. Removing a capability
or its tool, changing scope, stopping the run or cancelling it denies subsequent
requests. When the run stops or loses permission, the gateway cancels its active requests.
A discovered or cached tool is not a grant. Unsupported schemas fail closed,
without destination fallback.

Every tool the policy names must exist on the server. If one does not, every
call to that server fails, so a misspelt or renamed tool shows up on the first
call instead of silently missing from the agent's list. The error names the
missing tool and the tools the server offers, for example: `MCP server
"deepwiki" tools unavailable or unsupported: the policy approves
"ask_question", which the server does not offer; it offers
"ask_wiki_question", "read_wiki_contents", "read_wiki_structure"`. The agent
sees it, and the gateway's audit log records it as the deny reason.

| Message | Fix |
| --- | --- |
| `MCP registration "docs" has unknown key "headers"; a server takes "url" and optional "bearerTokenFile"` | Remove the key; credentials go in `bearerTokenFile`. |
| `MCP registration name "DeepWiki" is not a valid name …` / `… "sproozi" is reserved …` | Use a lowercase DNS label other than `sproozi`. |
| `capability "mcp.x" has no tool scope; add mcpServers.x.tools to the policy` | Add the tool scope (admission). |
| `MCP tool scope mcpServers.x is invalid: tool "t" arguments: unsupported MCP schema restriction "format"` | Remove the named keyword from the argument schema. |
| `MCP tool scope mcpServers.x is invalid: tool "t" arguments: MCP schema restriction "const" beside "$ref" has no effect in draft-07; wrap both in "allOf" …` | Move the named keyword and `$ref` into `allOf`, as above. |
| `MCP tool scope mcpServers.x is invalid: tool "t" arguments: MCP schema restriction "dependencies" has no effect in draft 2020-12; use …` | Write the keyword the message names, or declare the dialect you wrote for in the root `$schema`. |
| `MCP tool scope mcpServers.x is invalid: tool "t" arguments: MCP schema restriction "enum" has no value; give it one or remove it` | Fill in the blank keyword, or delete it if you want no restriction. |
| `MCP server "x" is not registered in the gateway's MCP registry` | Add it to `servers.json` and restart the gateway. |

## Check your configuration offline

`make verify-mcp` loads every `examples/*/servers.json` with the gateway's own
loader and checks the directory's `agentpolicy.yaml`, `agenttemplate.yaml` and
`agentrun.yaml`:

- every granted `mcp.<name>` is registered, scoped and has a budget. The gateway
  doesn't need one, but the examples run unwatched, so they set one;
- the scopes compile, and the run asks only for what the policy allows;
- admission accepts the run, and the runtime's harness gets a connection for
  each server;
- no two examples define a policy, template or run with the same name in one
  namespace.

To check your own configuration, put those four files in a directory under
`examples/` and rename the copied resources. Leave out `agentruntime.yaml` to
use the `mcp-research` runtime from `examples/mcp`, which only tells the agent
to use the tools Sproozi configured; add one only if your example needs a
different runtime, with its own name. Tool and argument names can only be
checked against the live server, with `hack/mcp-tools.py --policy`.

GitHub Actions runs the same checks on every pull request. `make verify-fast`
runs the Go tests under the race detector, but not the Python ones.

## Deliver ordinary Codex configuration

Set `AgentRuntime.spec.clientConfig.harness` to one of the [harness selectors](harnesses.md#harness-selectors)
for native run-local configuration. See [harness preparation](harnesses.md) for
the additional launch formats, provider setup and supported configurations.

For Codex, set `AgentRuntime.spec.clientConfig.harness: codex`. The controller
adds `codex-mcp.toml` to the immutable run contract ConfigMap. The trusted
launch command copies it into disposable Codex configuration before `codex
exec`:

```sh
export HOME=/home/agent
mkdir -p "$HOME/.codex/skills/sproozi-access"
cp /etc/sproozi/contract/codex-mcp.toml "$HOME/.codex/config.toml"
cp /etc/sproozi/contract/sproozi-instructions.md "$HOME/.codex/AGENTS.md"
cp /etc/sproozi/contract/sproozi-access.md "$HOME/.codex/skills/sproozi-access/SKILL.md"
```

The [example runtime](../../examples/mcp/agentruntime.yaml) does this already,
while retaining its command-line model-provider settings. Requested named MCP
capabilities become connections, followed by the `sproozi`
[control connection](sproozi-integration.md). A run requesting `mcp.deepwiki`
receives:

```toml
[mcp_servers."deepwiki"]
url = "https://sproozi-gateway.sproozi-system.svc:8443/mcp/deepwiki"
required = true

[mcp_servers."sproozi"]
url = "https://sproozi-gateway.sproozi-system.svc:8443/mcp/sproozi"
required = true
```

Codex uses the existing authenticated HTTPS proxy and trust bundle. MCP
connection configuration contains no provider credentials or upstream URLs.
Other clients can use these gateway URLs through the same proxy. Sproozi
generates configuration for every [harness selector](harnesses.md#harness-selectors). MCP
resources and prompts are not exposed.

## Protocol limits

Each incoming request creates its own upstream SDK session, discovers selected
tools, executes at most one call, then closes the session. Cookies, upstream session
IDs and workload headers are not shared across runs. This deliberately supports
independent tool operations; servers requiring conversational continuity are
unsupported. Standalone SSE listeners, sampling, elicitation, roots, managed stdio
and OAuth consent flows are outside this implementation. JSON or request-local
SSE responses use the official SDK with redirects and retries disabled.

Before upstream setup, the SDK decodes the JSON-RPC envelope. The bridge admits
`server/discover`, `initialize`, `tools/list`, `tools/call` and `ping` calls plus
initialization and cancellation notifications. Unsupported methods and retained
`subscriptions/listen` requests are rejected before upstream setup.

One overall 30-second request context covers protocol negotiation, legacy
initialization fallback, discovery and tool work. Upstream HTTP exchanges also
have a 30-second timeout. The SDK keeps its connection reader independent of
individual call cancellation so bounded cancellation notifications can be sent.
Notification delivery can take up to five additional seconds, and detached SDK
cleanup DELETE can use its separate HTTP timeout. The overall handler wall-clock
time can therefore exceed 30 seconds during cleanup. Request bodies are limited
to 64 KiB and upstream responses to 8 MiB. Discovery is bounded to eight pages
and 256 tools; policy selects
at most 128 tools per server and the registry holds at most 32 servers. Session
DELETE is attempted on close with the bounded HTTP timeout; provider-side
cleanup still depends on the remote server honouring deletion. Cancellation cannot
undo work already committed by a provider. The gateway uses MCP SDK v1.9.1. It waits up to
five seconds for the upstream server to answer a cancellation notification before
closing the session, and keeps the session reader active during revocation.

A configured budget spends one unit before each approved tool invocation, keyed
by Run UID and capability. Failed upstream attempts remain charged. Reconnecting
or changing policy does not reset consumption. The gateway treats an omitted
budget as uncapped, but the example check requires one, so reviewed examples
always cap their calls;
monetary ceilings are rejected because MCP supplies no trusted pricing. Discovery
and initialization have fixed per-request bounds but do not consume tool-call
units. The shared proxy also allows at most 2048 connections, shared by all runs, and
16 inspected connections per execution by default, set by
`SPROOZI_GATEWAY_MAX_CONNECTIONS` and
`SPROOZI_GATEWAY_MAX_SESSIONS_PER_EXECUTION`; see [transport limits](security-hardening.md#protect-transport-and-identities).
Audit records the run, named capability, Protocol tier, approved tool and
fixed outcome, without argument values, results or provider diagnostics. Provider
failures return fixed messages; successful tool output remains provider content.

## Local sessions

A local Codex, Claude Code or Copilot session can use the same registered servers through
this machine's gateway. Add to the `gateway` object in `config.json`:

| Key | Value |
| --- | --- |
| `mcpAuthority` | The exact DNS name and port 443 workers use for the gateway's MCP endpoint. `sproozi init` sets `mcp.sproozi.internal:443` and covers it in the gateway certificate; a hand-written configuration's certificate must cover it. |
| `mcpRegistryFile` | Absolute path of a private `servers.json` in the format above. |
| `mcpCredentialsDirectory` | Absolute private directory holding the files `bearerTokenFile` names, when a server needs a credential. |
| `mcpPolicy` | The `mcpServers` map of an AgentPolicy: server name to approved `tools`. |

Add an allowance for each server to the top-level `allowances` object in
`config.json`, such as
`"allowances": {"mcp.deepwiki": {}}` for no limit, or
`"allowances": {"mcp.deepwiki": {"units": {"bounded": true, "value": 10}}}` for
at most 10 tool calls,
beside the allowances already there, then restart the service with
`sproozi service stop --leave-running` and `sproozi service start`. Monetary MCP
allowances are rejected because MCP has no trusted pricing. A unit bound must be
positive; leave a server's allowance out to forbid it. Without one, nothing in
Sproozi stops an agent whose calls cost money or reach the provider's rate
limit. Sproozi generates
the client configuration for each session from these allowances: Codex
`mcp_servers` options, Claude Code's `--strict-mcp-config` file and
Copilot's `--additional-mcp-config`, each beside the `sproozi` control
connection.

The gateway serves each approved tool's input schema as the server sent it.
Claude Code leaves out, without an error, any tool whose input schema has a
top-level `allOf`, `anyOf` or `oneOf`, and keeps the server's other tools
(observed with Claude Code 2.1.325). `python3 hack/mcp-tools.py URL --policy
FILE` warns about such an approved tool. Ask the server's owner to move the
combination inside a property.
