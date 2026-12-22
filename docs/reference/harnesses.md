# CLI harnesses

A harness runs the agent loop, conversation and tools. Sproozi supplies its
container environment and controls external service access. This page describes
supported clients, launch settings and completion checks.

Harnesses come in two tiers:

- An [AgentRun harness](../../GLOSSARY.md#agentrun-harness) is any value of
  `AgentRuntime.spec.clientConfig.harness`. Sproozi renders its MCP
  configuration into each run's immutable contract.
- A [managed harness](../../GLOSSARY.md#managed-harness) is also a native kind
  for `sproozi run`, `stop`, `resume` and `move`, described under
  [managed interactive sessions](#managed-interactive-sessions).

To add one, follow [Add a harness](../contributing/add-a-harness.md).

## Harness selectors

This table is the reference list; other pages link here. It matches the
registry in [`internal/harness/registry.go`](../../internal/harness/registry.go).
If `harness` is omitted, the administrator's launch command prepares client
configuration. Unknown values fail validation and contract preparation.

| Selector | Managed | Immutable contract file | Native connection format |
| --- | --- | --- | --- |
| `codex` | yes | `codex-mcp.toml` | Codex `mcp_servers` TOML |
| `claude-code` | yes | `claude-mcp.json` | Claude Code `mcpServers`, HTTP transport |
| `copilot` | yes | `copilot-mcp.json` | GitHub Copilot CLI `mcpServers`, HTTP transport, all tools |
| `opencode` | no | `opencode-mcp.json` | OpenCode `mcp`, remote transport, OAuth disabled |
| `hermes` | no | `hermes-mcp.json` | Hermes `mcp_servers`, Streamable HTTP |

Every harness needs an MCP client: there is no harness without the `sproozi`
control connection ([ADR 0039](../adr/0039-one-harness-registry-and-the-mcp-requirement.md)).

Requested named `mcp.<server>` connections appear, followed by the `sproozi`
control connection, which every selected harness receives. Each points to the
shared gateway's `/mcp/<server>` route. Provider URLs and credentials are absent.
The gateway continues to check the run and live policy on each call; rendered
configuration cannot grant tools. Native `kubernetes.read` MCP configuration
remains an explicit trusted launch setting, as in the [Kubernetes MCP reference](kubernetes-mcp.md).

For Claude Code, OpenCode, Hermes and Copilot, contract preparation also writes `instructions.txt`
from the template's trusted instructions and `request.json` from the run's
untrusted task and event context. The original `input.json` remains available.
The examples pass these separately through each harness's native input mechanism.
Every selected harness also receives `sproozi-instructions.md` and
`sproozi-access.md`; see [Sproozi integration and diagnose](sproozi-integration.md)
for where each harness places them.
The complete ConfigMap, including native files, must match on retry. Additional
files, binary data, changed selectors and changed instructions fail closed.

## Launch and configuration ownership

The administrator owns the image, model and Pod command. Sproozi does not
require a fixed client release. The repository's client images install the
releases pinned in [`hack/clients`](../../hack/clients/README.md); build with
other releases by changing those lockfiles. Sproozi
renders public connection configuration and owns Pod identity, network access,
deadlines, cancellation and cleanup. It does not replace the CLI's agent loop.
Use the [stock runtime examples](../../examples/harnesses/README.md), supply reviewed
digest-pinned images and select the runtime in `AgentTemplate.spec.runtimeRef`.
The completion container is still named `agent`.

Codex replaces the launch shell with the stock process. Claude Code uses
`claude-launch.py`, from its immutable contract: this Python 3 helper prepares a
fresh native home (`$HOME/.claude`), runs one stock `claude --print` with the
approved instructions appended to its system prompt and `request.json` as its
prompt, and publishes Claude Code's final `--output-format json` `result` in the
UID-bound termination-file envelope, truncated to the limit and marked when it
is. An error record, a nonzero exit or a missing or malformed record fails the
container with no result. Claude Code's output goes to a file, not a pipe, so a
tool process left holding standard output can't delay completion. When the
runtime has a sign-in (`clientConfig.signIn`), the helper gives Claude Code no
key placeholder and keeps its `.credentials.json` in step with the mounted login
store while it runs, as the managed-session supervisor does
([ADR 0054](../adr/0054-claude-code-agentruns-launch-through-a-helper.md)).
`claude-launch.py --login` runs Claude Code interactively with the same sync, to
sign in once into a login store (see [AgentRuntime](agentruntime.md#harness-sign-in)).

OpenCode can exit zero on an API denial and lose terminal JSON stdout events.
Sproozi therefore supplies `opencode-launch.py` in its immutable contract. This
small Python 3 adapter starts the stock CLI, forwards termination signals, and
then reads the harness conversation through OpenCode's session list and
export. It requires fresh session state, one root session, and a completed final assistant response for the last user request,
with no native error and a matching terminal `step-finish` reason. A missing,
malformed or ambiguous result fails the container. It does not interpret the
answer or decide whether the task was useful. Export inspection is bounded to
8 MiB. The adapter checks completion without replacing the agent loop.

GitHub Copilot CLI replaces the launch shell with one stock `copilot --prompt`
invocation. Its exit status is trustworthy: it exits nonzero when the model
call fails or the gateway refuses it, and zero only after its final `result`
record. With `--output-format json` its standard output is one JSON event per
line. Copilot has no system prompt flag, so the example writes the trusted
instructions and both integration files to `$COPILOT_HOME/copilot-instructions.md`,
which Copilot adds to its system prompt, and passes `request.json` as the
prompt. Copilot also loads `AGENTS.md` and similar instruction files from the
workspace; `--no-custom-instructions` would disable the Sproozi file too.
Copilot names MCP tools `<connection>-<tool>`, such as `sproozi-diagnose`.

Hermes uses `hermes-launch.py` around one native `chat --oneshot`
invocation. The helper loads fresh native configuration, passes trusted template
instructions as a temporary system prompt, and selects only configured MCP
toolsets through reserved `sproozi-mcp-<server>` aliases. This avoids native built-in toolset name collisions. It disables
discovered rules. It validates a single successful native terminal
result, preserves process failure and signals, and publishes its final text in
the UID-bound termination-file envelope. It truncates by encoded UTF-8 envelope
size and marks incomplete text explicitly. Missing or malformed native completion
fails the container; output text does not determine task quality. The helper
runs as PID 1, forwards signals to the native process group and reaps children.
The official image's root/s6 startup is bypassed in bounded non-root sandboxes.
The separate persistent assistant uses stock image startup and native state.

The Hermes runtime example opts into the gateway's native Kubernetes Pod-list
MCP connection with `--kubernetes-mcp`. This is trusted configuration; calls
still require the requested `kubernetes.read` grant and live namespace/resource
policy. Removing the flag disables the connection.

For ordinary runs, client state belongs in disposable `/home/agent`. Do not
mount existing user homes, authentication stores or sessions. Claude Code's
strict MCP flag excludes other MCP sources, and its settings flags exclude
user/project settings and hooks. OpenCode's custom config normally merges with
other settings, so its example also disables project config and isolates global
state. Its `--pure` mode disables external plugins; the example also disables
discovered skills, sharing, auto-updates, catalog fetching and LSP downloads.
Copilot's example loads the contract's MCP file with `--additional-mcp-config`,
disables its built-in GitHub MCP server, sets `COPILOT_OFFLINE=true` so it makes
no GitHub sign-in, telemetry or update requests, and disables remote control.
These settings limit automatically loaded client features. The gateway and
enforcing CNI remain responsible for permission checks and network restrictions.

The native formats follow the official [Claude Code CLI reference](https://code.claude.com/docs/en/cli-reference),
[OpenCode configuration](https://opencode.ai/docs/config/) and
[OpenCode MCP reference](https://opencode.ai/docs/mcp-servers/), and
`copilot help environment`, `copilot help providers` and `copilot mcp --help`
for the GitHub Copilot CLI.

## Managed interactive sessions

The [session service](../../cmd/sproozi/README.md) preserves a selected stock
TUI while moving its harness conversation and Git workspace from Docker to a
fixed Kubernetes profile and back. Managed launches require an explicit
immutable `codex`, `claude-code` or `copilot` selector. Both placements, the
profile and the checkpoint must use the same selected harness. A move cannot
switch harnesses. OpenCode and Hermes runs can't be moved.

The workflow in [Run a task in a cluster, then resume it locally](../guides/portable-workflows.md) supports cluster tasks for managed Codex and Claude Code. Its completion
observer requires a new completed turn of the submitted task: for Codex, the
task text in its rollout; for Claude Code, the prompt its `UserPromptSubmit`
hook reports. A Claude Code task's result is the reply at the checkpoint's
selected transcript leaf. It then follows the usual stop,
finalized usage and checkpoint steps. A later local resume gets fresh
permissions.

A cluster executor runs one harness. Codex and Claude Code executors each run
tasks and
[interactive sessions the cluster owns](../guides/portable-workflows.md#start-a-session-on-the-cluster-and-attach-from-anywhere);
an executor answers a task for another harness `unsupported`. Codex and Claude Code on one cluster are two executors in two
namespaces, which the CLI chooses with `--namespace`
([Claude Code executor example](../../examples/portable-workflows/kubernetes/claude/kustomization.yaml)).
An executor configured with `repositories` or `projects` for a harness it
cannot start work for, such as Copilot, fails at start-up with
`work: fixed owner configuration required`; configured without them, it still
runs sessions of its harness moved to it.
A Claude Code session started on the cluster starts Claude Code fresh, as a
local Docker session does: the supervisor writes onboarding as complete and
the workspace as trusted before launch, so no first-run or folder-trust
dialog waits for input. Its first stop after a completed turn binds the
conversation Claude Code reported through its hooks. If Claude Code exits by
itself, for example on `/exit`, the session's files and conversation are saved
([ADR 0101](../adr/0101-a-deadline-saves-the-work-as-it-was.md)).
Managed launches also receive the user's [profile](profile.md): Codex in
`$CODEX_HOME/AGENTS.md` and `$CODEX_HOME/skills`, and Claude Code as a section
appended to its system prompt and a `profile` plugin, because its isolated
settings sources exclude user memory, and Copilot in
`$COPILOT_HOME/copilot-instructions.md` after the approved instructions and in
`$COPILOT_HOME/skills`. The profile stays outside the checkpoint
and never replaces the approved developer instructions. From 0.176, Codex
lists skills to the model by name and path only; the managed launch sets
`features.omit_skill_descriptions=false`, so the model also sees each skill's
description, which says when to use it.
Managed Codex MCP connections and placeholder Kubernetes configuration are
regenerated for each launch; portable history cannot select upstream credentials
or server registrations. Managed Claude Code loads the same connections as
`--strict-mcp-config` entries and managed Copilot with
`--additional-mcp-config`. The Claude Code supervisor submits a task as the
launch's prompt and counts only the turn that prompt started; cluster executors
don't accept Copilot tasks yet.

| Managed selector | Selected native state | Completed-turn observation |
| --- | --- | --- |
| `codex` | The rollout of the conversation in use, and those it continues after a fork or after going back | The last turn's recorded end, its tool calls settled and no subagent in a turn |
| `claude-code` | One primary project transcript, of the conversation in use | Its status record `idle`, or its prompt, tool and Stop hooks, plus a settled transcript whose last reply has a result for every tool call |
| `copilot` | One `session-state/<id>/events.jsonl` journal, of the session in use; the supervisor chooses the first one's ID with `--session-id` | The main agent's last `assistant.turn_end` after an answer with no tool requests, every tool and `!` command finished and no error or abort after it, once terminal input has settled ([ADR 0048](../adr/0048-github-copilot-cli-is-a-managed-harness.md)) |

The supervisor owns the PTY across attachment disconnects. On Linux it runs
as the only child of the agent container's PID 1, the same `native-session`
binary, which forwards SIGTERM and SIGINT to it, continues it if it is
stopped, reaps every process the harness leaves behind and exits with the
supervisor's status. The checkpoint helper, PID 1 of its own container,
reaps the same way ([ADR 0094](../adr/0094-the-agent-containers-pid-1-reaps-and-the-supervisor-is-its-child.md)).
It uses the installed
client without an exact-version check. The
[recorded round trips](../../test/acceptance/reports/verified-session-mobility.md)
used Codex 0.161.0 and Claude Code 2.1.27; movement hasn't been re-recorded with
the currently pinned Codex 0.177.1 and Claude Code 2.1.337. The selected state and workspace are
published together under `/workspace/session`; personal homes, caches, provider
credentials and previous launch settings are excluded. Every visit supplies
fresh trusted configuration, gateway access and the same approved instructions.
Claude's transcript can include context and prompt snapshots. These remain
history and do not establish approved instructions or permissions. The same holds for Codex's
conversation. The destination still requires fresh admission.

A move blocks new input and waits for the current turn and its tools to finish.
A turn that failed or was interrupted has finished; one whose model call the
agent is still retrying has not ([commands](session-commands.md#stopping-removing-and-recovering)).
It then revokes access and confirms that the container stopped before capturing
the checkpoint.
Claude Code and Copilot use controlled native process shutdown after their
ended-turn observation; Codex uses native quit after its ended-turn
observation. Hooks and journals run
inside the sandbox, so they are only hints. They can't grant gateway permission,
record finalized usage or prove that the container stopped. Forced
cancellation revokes first. See [ADR
0011](../adr/0011-native-session-compatibility-and-completion.md).

The managed Codex launch uses `--sandbox danger-full-access` to run tools within the outer container boundary. The restricted sandbox
kernel does not support the inner bubblewrap sandbox. It also passes `--ask-for-approval never`. An administrator-owned
`codex exec` launch, such as the [MCP example](../../examples/mcp/agentruntime.yaml), needs `-c 'approval_policy="never"'`:
from Codex 0.174, `codex exec` refuses any tool call that asks for approval, such as an MCP tool call.
Claude uses fixed `bypassPermissions`, with the client's confirmation of it
already accepted in the launch's settings so a task starts unattended. Its tools are Bash, Read, Edit, Write, NotebookEdit, Glob, Grep, `Agent` for subagents, `Skill` for the profile's skills and `sproozi:sproozi-access`, and the tools of its MCP connections (`mcp__<server>__<tool>`, such as `mcp__sproozi__diagnose`). Tasks have the same tools.
Subagents and commands always run in the foreground: the turn waits for them. A subagent works in the workspace: a worktree of its own is refused, because a checkpoint would leave it out. `/background` is switched off. Claude Code's web tools, questions to the person, scheduled wake-ups and sending files are not available.
Copilot uses `--allow-all` with its built-in GitHub MCP server disabled. All
rely on the outer non-root, read-only, capability-restricted container and
enforced gateway network boundary. Portable history cannot select these settings.

Every managed Claude Code session also sets `attribution.sessionUrl` to
`false`, so Claude Code leaves the link to a [remote
control](session-commands.md#remote-control) session out of commits and pull
requests.

### Repository configuration

What each managed harness loads from the repository it works in:

| Harness | Instructions | Settings, hooks, skills and MCP servers |
| --- | --- | --- |
| `claude-code` | `CLAUDE.md`, `.claude/CLAUDE.md`, `.claude/rules`, and what they import from inside the repository | None |
| `codex` | `AGENTS.md` | `.codex/config.toml`, because the launch marks the workspace as trusted, except keys the launch sets itself. A hostile repository can have an MCP server's command run at launch |
| `copilot` | `AGENTS.md`, `CLAUDE.md`, `.github/copilot-instructions.md` | Skills, the hooks in `.github/hooks` and `.claude/settings.json`, and the servers in `.mcp.json`. A hostile repository can have these commands run at launch |

A repository's commands run inside the sandbox with what the agent itself has:
the same files, gateway permissions and sign-in. They can't widen those. Run an
untrusted repository with Codex or Copilot only where you would let the agent run
that repository's code.

Claude Code leaves out an import from outside the repository, and rules and
imports that are links out of it. It does follow a `CLAUDE.md` or `.claude` that
is itself such a link. That reads nothing the agent couldn't read with its tools.
It doesn't load `CLAUDE.local.md`, a `CLAUDE.md` in a subdirectory, or the
repository's commands and agents ([ADR 0102](../adr/0102-claude-code-has-its-file-tools-subagents-and-the-repositorys-instructions.md)).

### Claude Code transcripts

A Claude transcript that records a rate-limit (429) retry is supported once a
later successful reply follows it. A Bash command that exits non-zero or an MCP
tool that reports an error ends its call, as a successful call does; a call the
user interrupts does not. A call of any tool still running, a subagent's
included, blocks the stop until it ends. A subagent's own transcript is kept
with the chat it belongs to, and so is its report to the main agent. Background tasks and imported personal settings
are not supported. Each picture or PDF that Claude Code reads is kept in the
conversation at about 2.8 times its size, every time it is read: a 5 MB PDF takes
14 MB, and a 12 MB one 34 MB. A session whose conversation and files are over the
[checkpoint limit](local-installation.md#defaults), `local.maxCheckpointBytes`,
can't be saved.
New input after a completed Claude turn means that turn's completion no longer
counts. [ADR 0011](../adr/0011-native-session-compatibility-and-completion.md)
records the transcript edge cases.

## Model providers

Every harness can authenticate in any of three ways: a gateway-held API key, a
gateway-held sign-in (a stored token, or OpenAI's ChatGPT plan mode), or its
own sign-in, which the gateway forwards while still inspecting and counting
each call. Provider hosts and sign-in requests come from one provider table;
see [ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md),
[local setup](../guides/local-sessions.md#choose-how-an-agent-signs-in) and
[AgentRuntime sign-in](agentruntime.md#harness-sign-in). The rest of this
section describes gateway-held credentials.

With a gateway-held credential, each client sends a public placeholder key,
which the gateway replaces. In an AgentRun Pod, the controller sets
`OPENAI_API_KEY` only for `codex`, whose provider configuration reads it
(`env_key`), and for a runtime that names no harness. `claude-launch.py` sets
Claude Code's `ANTHROPIC_API_KEY`, `hermes-launch.py` sets Hermes's
`OPENAI_API_KEY`, and the OpenCode and Copilot examples set their key in the
launch command (`apiKey`, `COPILOT_PROVIDER_API_KEY`). A managed session's
supervisor gives its harness the placeholder in the launch environment.

Codex, Hermes and the OpenCode and Copilot examples use the existing OpenAI
Responses route. Copilot runs in its bring-your-own-key mode
(`COPILOT_PROVIDER_BASE_URL`, `COPILOT_PROVIDER_WIRE_API=responses`), so it
needs no GitHub account or Copilot subscription. With a Copilot plan instead,
leave out the `COPILOT_PROVIDER_*` variables and give Copilot a GitHub token
as `COPILOT_GITHUB_TOKEN`, through
[`clientConfig.signIn`](agentruntime.md#harness-sign-in) (its own sign-in) or
the gateway's `copilot-sign-in-token` (for a managed session, set
`nativeSession.signInToken`). Its own `/login` in a managed session runs
GitHub's device flow through a `/login/` path route on `github.com`, beside the
GitHub capability's Git route. The gateway then serves Copilot's model
API (`/responses`, `/v1/messages`, `/chat/completions`, the model catalogue
`/meta`, or `/models` before Copilot 1.0.106, and `/auto`)
and its account requests on `api.github.com`, and refuses GitHub's built-in
MCP server, agents, experiments and telemetry. With Copilot's own sign-in the
account requests are every `GET` under `/copilot_internal/` and `/copilot/`.
With the gateway's `copilot-sign-in-token` they are exactly
`/copilot_internal/user`, `/copilot_internal/managed_settings`,
`/copilot_internal/team_customizations` and `/copilot/mcp_registry`: any
other path, such as GitHub's Copilot token exchange, is refused, and
`/copilot_internal/user` is answered with only the fields Copilot reads
([model provider guide](../guides/model-provider-auth.md#copilot-account-requests)).
The `GET /copilot_internal/managed_settings` route accepts the client identity
and version query parameters and returns GitHub's policy response unchanged.
Other account routes refuse queries under a gateway-held token. A refused relay request records
its HTTP method and whether query parameters were present, without their
names or values. Copilot loads
MCP servers, including Sproozi's, only if its account allows them
(`is_mcp_enabled`). Models that stream chat completions, such as Gemini, are
refused.
OpenCode uses a configured bundled OpenAI SDK provider rather than an external
execution server. OpenAI API-key or ChatGPT authentication remains administrator
configuration. ChatGPT compatibility is established for the recorded Codex
path; it has not been established for OpenCode. With an API key the gateway
accepts `GET /v1/models`, `POST /v1/responses` (JSON or SSE) and
`POST /v1/chat/completions` (JSON only; a streaming request gets a 403 with
code `streaming_not_supported`). ChatGPT mode accepts only `GET /v1/models` and
`POST /v1/responses` with `store:false` and `stream:true`. See
[protocol and budgets](../guides/model-provider-auth.md#protocol-and-budgets).

Claude Code uses Anthropic's native Messages API through the reserved
`api.anthropic.com:443` route and `model.inference` grant. Set `ANTHROPIC_API_KEY`
on the trusted gateway through the optional `anthropic-api-key` key of the
`model-gateway-credentials` Secret, or a gateway-held sign-in token through
`anthropic-sign-in-token`. No key enters the sandbox; the example supplies only
a harmless placeholder. A Claude subscription works either as that token or as
Claude Code's own sign-in, described above. In API-key mode, at least one
OpenAI or Anthropic key or token must be configured when model inference is
enabled. Anthropic-only operation does not require an OpenAI key. Bedrock,
Vertex and remote-control integration are outside this contract.

### Headers on model calls

The model endpoint treats the two provider protocols differently
([ADR 0076](../adr/0076-the-model-endpoint-relays-headers-by-protocol.md)).
Matching is by header name, ignoring case.

| Direction | Anthropic Messages (`api.anthropic.com`, Copilot's `/messages`) | OpenAI (OpenAI, ChatGPT, Copilot's `/chat/completions`) |
| --- | --- | --- |
| Request to the provider | Only `Content-Type`, `Accept`, `Anthropic-Beta` and a credential. `Anthropic-Version` is always `2023-06-01`. Copilot's Messages route also forwards the harness's other headers. | Every header except those below. |
| Response to the sandbox | Only `Content-Type` and `Request-Id`. A provider's non-2xx answer is replaced by the gateway's own error. | Every header except `Set-Cookie`, `Set-Cookie2`, `Openai-Organization` and `Openai-Project`; under a gateway-held credential also `X-Error-Json` and `Content-Length`. |

Never forwarded to the provider, on any route: `Cookie`, `Proxy-Authorization`
and `Content-Encoding`, and the gateway removes `Accept-Encoding` so its own
transport negotiates compression. A gateway-held credential replaces the harness's `Authorization` and
`X-Api-Key`; the harness's own sign-in is forwarded, so with its own Anthropic
sign-in both headers reach Anthropic and the provider chooses. With a
gateway-held OpenAI key, token or ChatGPT sign-in the gateway also removes the
harness's `OpenAI-Organization`, `OpenAI-Project` and `ChatGPT-Account-ID`
before it sends the credential; with the harness's own sign-in it forwards them.

The four denied response headers are dropped in every credential mode, for
streamed, JSON and non-2xx answers alike. The first two set cookies the gateway
never sends back; the others name the organisation and project of the
credential, which under a gateway-held key is the administrator's.
`X-Error-Json` repeats the provider's error, whose text can name the same
([provider errors](../guides/model-provider-auth.md#provider-errors)). A new
identifying header from a provider is relayed until the list names it.

The gateway certificate must cover `api.anthropic.com` when its handler is
active. The sandbox trust bundle must include the inspection CA. A disabled
Anthropic authority stays reserved, so generic destination egress cannot supply
weaker access to the provider. With a gateway-held credential, workload provider
credentials and account headers don't select the account: the gateway replaces
them and refuses redirects.

Messages supports `POST /v1/messages`, optionally with `?beta=true`, JSON and
SSE. The gateway streams SSE to the client as it arrives and settles the call
from the usage in `message_start` and `message_delta` once `message_stop`
arrives. Tool-use stop
reasons complete one model response; the stock CLI continues its own loop.
Token counts include ordinary input, cache reads, cache writes and output, for
[every pass](../guides/model-provider-auth.md#calls-that-make-several-passes)
reported in `usage.iterations`. Both
provider routes share the same run's `model.inference` account.

A self-contained Anthropic call whose content is all text makes a
[bounded reservation](../../GLOSSARY.md#bounded-reservation) from its request
bytes and `max_tokens`, so Claude Code's calls within a run can proceed in
parallel while their reservations fit, including calls that replay extended
thinking. A call that carries an image or a document, enables a provider-run tool or references input
its bytes don't contain reserves all remaining capacity and runs alone, and so
does every later call of a conversation that holds one, as does every Codex and ChatGPT-mode call, which carry no output
bound. A call interrupted after the provider received the whole request, such
as by Esc, is charged an estimate, even before the response headers arrive;
see [calls that aren't charged](../guides/model-provider-auth.md#calls-that-arent-charged)
for the free cases. See
[interrupted calls](../guides/model-provider-auth.md#interrupted-calls). The
whole reservation is charged when no estimate is possible, or at a budget cut;
see [unverifiable calls](../guides/model-provider-auth.md#unverifiable-calls).
Successful provider usage settles the actual consumption; known rejected
provider responses release the reservation. On both routes, a request with
`background` other than omitted, `null` or `false`, or `n` or `best_of` other
than omitted, `null` or 1, is refused with a 400 before inference, because the provider would do work the gateway can't
see or bound; see
[protocol and budgets](../guides/model-provider-auth.md#protocol-and-budgets). Cost-bounded
API-key inference now requires an exact positive input/cached/output price row
before provider work and selects `service_tier: default`, refusing explicit
nondefault tiers. Workload account/project selector headers are removed in both
OpenAI authentication modes. The API-key route still lacks a complete billable-field
allowlist and pricing for all hosted/non-token work. Harness-executed tool
declarations are preserved. Neither route provides a hard provider-spending
guarantee. See [model admission](../guides/model-provider-auth.md#protocol-and-budgets).

For a monetary cap, configure an exact model row in administrator pricing with
positive input, cached input and output rates. Cache creation also requires
`cacheWrite5mMicrosPerMillionTokens` or `cacheWrite1hMicrosPerMillionTokens` for
any consumed category. Rates are microdollars per million tokens. Missing model
pricing denies Anthropic and OpenAI requests before inference, with a 403 and
nothing charged; a consumed category without a rate charges the whole
reservation, after the output has reached the client. An interrupted call is
charged the same way when its stream has already reported tokens in a category
without a rate, instead of an estimate, and an unbounded call is cut when its
stream reports them. A pricing file should therefore carry
both cache-write rates for any model used with prompt caching. Explicit one-hour cache
requests, hosted billable tools, nonstandard service tiers, `context-1m`
long-context betas in `anthropic-beta` and other unpriced extras are denied
under a monetary cap. The pricing table has no long-context premium rate.
Other `anthropic-beta` values, such as those the stock client sends, are
forwarded. Capped requests select `standard_only`
explicitly, including when the client omits its service tier, because the
provider defaults to automatic Priority capacity selection
([service tiers](https://platform.claude.com/docs/en/api/service-tiers)). The verifier still accounts for separate
cache-write TTLs when the provider reports them. Consult current provider prices
when creating the administrator table.

Codex keeps the developer instructions that a conversation started with. A
session resumed with other approved instructions, or a conversation that someone
started in the ChatGPT app, has the current ones added: the supervisor writes
them as `additional_developer_instructions`, the only setting in
`/etc/codex/requirements.toml`. It does so for every resumed Codex session and
for every one launched for remote control. If your organisation sets `additional_developer_instructions`
for your ChatGPT workspace, its text applies in those conversations and Sproozi's
is left out. See [ADR 0098](../adr/0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md).


Copilot's pinned version is in [`hack/clients/copilot/package.json`](../../hack/clients/copilot/package.json). Launches omit the removed `--no-remote` option;
no replacement remote-session setting is imposed. `--disable-builtin-mcps`
disables its automatic GitHub MCP integration, while the explicitly rendered
MCP configuration still loads. `--no-auto-update` keeps the image's tested
client version; `--allow-all` avoids permission prompts inside the approved
sandbox. Batch AgentRuns also use `--no-ask-user`. Bring-your-own-key mode
sets `COPILOT_OFFLINE=true`; GitHub-authenticated sessions do not.
