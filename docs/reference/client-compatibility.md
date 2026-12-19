# Standard client compatibility

Agents can use ordinary command-line tools. The administrator-owned Pod template
supplies proxy settings, trust material and client configuration for `kubectl`,
`git`, `gh` and the approved package client. Every one of these clients,
including `kubectl`, must use the same shared authenticated gateway. No
Sproozi-specific agent command or MCP server is required, and no local
proxy/sidecar is injected.

The optional [Kubernetes MCP connection](kubernetes-mcp.md) exposes one Pod-list
tool through the same gateway and permission checks. [Configured remote MCP
servers](configured-mcp.md) use named `mcp.<server>` capabilities.

## Supported client operations

The approved Codex demo image must contain Codex CLI, kubectl,
git, gh and curl. Supported operations include Kubernetes discovery, Git smart HTTP clone/fetch/push and GitHub
REST PR creation through `gh api --method POST repos/OWNER/REPO/pulls`. That
request takes no query string, and its body is a JSON object with exact,
unique keys: the string fields `head`, `base`, `title` and `body`, and the
boolean fields `draft` and `maintainer_can_modify`. The gateway refuses any
other field, such as `head_repo` or `issue`, and forwards a body rebuilt from
the checked values. The
gateway also implements a narrow GraphQL subset, but `gh pr
create` can use fragments and parent-repository selections outside that
subset and is denied. The demo deliberately uses the REST operation rather than
expanding the GraphQL grammar or weakening repository authorization. PyPI
support is limited to exact, SHA-256-locked wheels when the independent
`packages.install` capability is granted. Unsupported clients or operations must
be denied by the trusted gateway, rather than silently treated as an allowed
host connection.

## Bounded GraphQL reads

The GraphQL route accepts the named `RepositoryInfo` and `PullRequestByNumber`
queries with exact declared variables and repository/PR argument bindings. It
validates the selected fields and forwards a reconstructed document. Fields may
be reordered or omitted within these allowed selections:

| Operation and declared variables | Allowed fields |
| --- | --- |
| `RepositoryInfo($owner: String!, $name: String!)` | `id`, `name`, `nameWithOwner`, `owner { login }`, `defaultBranchRef { name }` |
| `PullRequestByNumber($owner: String!, $repo: String!, $pr_number: Int!)` | `id`, `number`, `url`, `title`, `body`, `state`, `headRefName`, `headRefOid`, `baseRefName`, `repository { nameWithOwner }` |

Aliases, directives, fragments, additional variables, argument rebinding, extra
fields and trailing operations are rejected. This is a finite client contract;
registering an allowed repository does not authorize arbitrary GraphQL. The
existing narrow PR mutation path has its own validation and repository read-back.
Use the bounded REST `gh api` workflow above for the pinned gh client.

## Model responses

The model path accepts JSON responses and Responses API SSE. The gateway
streams SSE events to the client as they arrive, and settles the budget from
the usage in the terminal `response.completed`, `response.incomplete` or
`response.failed` event. A stream that is cancelled, truncated or ends without
usage is charged an estimate; see
[interrupted calls](../guides/model-provider-auth.md#interrupted-calls). Each
call may stream until the
[model call deadline](../../GLOSSARY.md#model-call-deadline), 20 minutes by
default. Chat Completions streaming and model calls over a WebSocket are
unsupported.
Responses token accounting uses the provider's `input_tokens`, `output_tokens`
and `input_tokens_details.cached_tokens` fields, as documented in the [Responses
API](https://developers.openai.com/api/reference/cli/resources/responses/methods/retrieve)
and [streaming
guide](https://developers.openai.com/api/docs/guides/streaming-responses).

A runtime need not contain Codex or the demo's CLI tools. Its external clients
must use the authenticated proxy and trust configuration. Per-run bypass is
unsupported.

## Additional CLI harnesses

Native configuration and trusted launch examples also exist for Claude Code,
OpenCode and Hermes. Claude Code uses the reserved Anthropic Messages model
route; OpenCode
uses the existing OpenAI route with completion normalization for its native
session result. The [harness reference](harnesses.md) describes launch settings,
provider configuration and managed-session compatibility. Anthropic Messages streaming is relayed as it
arrives and settled from its reported usage, like the OpenAI Responses path. Claude and ChatGPT
subscriptions work as a gateway-held sign-in or the harness's own sign-in
([ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md)). Bedrock, Vertex, and Claude Code/OpenCode
persistent services and managed loops are outside the supported configuration.
