# 0011: Native session compatibility and completion

Status: accepted
Date: 2026-10-11
Implementation: pinned foreground Codex and Claude compatibility verified
Live extended Codex and ordinary Claude roundtrip acceptance: passed on 2026-10-12
Unassessed: Claude's full held placement move/cancel matrix and broader native state

Current compatibility policy: [ADR 0015](0015-default-clients-and-native-tool-schemas.md)
replaces exact client-version selection and extends supported native context
records. Identity, completion, writer-fencing and accounting rules remain in effect.
[ADR 0032](0032-stopping-a-visit-with-no-native-conversation.md) adds a stop for a
first visit with no conversation at all, and Claude's `StopFailure` hook to
recognize a failed-only first turn; every other conversation needs a completed
turn, except that since 2026-12-19 it may have ended on an error or an
interruption (ADR 0035).
[ADR 0035](0035-bounded-graceful-stops-and-settled-input.md) lets gated input
that stays quiet for three seconds stop blocking an earlier completion, bounds
each graceful wait, and accepts Claude's `system` request caches.

## Problem and constraints

ADR 0007 ([removed](README.md#removed)) selected a complete Codex round trip
followed by an independently verified Claude Code extension.
Both must preserve the stock interactive terminal and native UUID. A common
summary format or a prompt interface around headless execution would change that
experience. Each client also needs its own native state and completion checks.
A provider's final response, displayed assistant text and a stopped PTY are
insufficient evidence that a transferable native conversation exists.

The retained grounding, competing designs and synthesis separated native
continuity from placement authority. [ADR 0008](0008-selected-native-and-git-checkpoints.md)
records selected checkpoints; [ADR 0009](0009-runtime-backends-and-sealed-accounting.md)
records runtime fencing and sealed accounting; [ADR 0010](0010-managed-session-authority-and-admission.md)
records fresh admission and authority. This decision covers the client-specific
compatibility and completion mechanisms exposed by the second adapter.

## Decision and reasons

Require an explicit immutable native kind, `codex` or `claude-code`, in managed
launches and admission. An empty selector is invalid. Pin Codex to 0.161.0 and
Claude Code to 2.1.27. Activation observes the actual fixed executable's version
with a fresh explicit environment and a bounded observation time. Native history
must separately match the selected UUID and supported version. A session cannot
change its native kind during a move; a destination must support that same kind.

Write version 2 checkpoints with an explicit kind and exactly one matching native
state, plus the selected Git workspace. Retain a separate decoder for version 1
Codex artifacts. That decoder recognizes the old Codex format explicitly; it does
not make an absent selector a default for new artifacts or launch contracts.
Restore validates both components in inert staging and publishes the pair
atomically. Claude's exact primary transcript is restored under the destination's
native project path without rewriting its historical cwd or conversation rows.
Metadata describes the exact artifact and native identity, not permission to run.

Generate trusted launch configuration independently on every visit. Provider
credentials, fresh gateway access, model selection, hooks and native preferences
do not come from the checkpoint. Codex history retains its initial developer
instructions on resume, so admission checks the actual initial instruction digest
and keeps the approved digest invariant. Claude's pinned transcript contains no
approved system instruction block. Its adapter cannot make the same assertion
from native bytes. The trusted launch retains the approved digest independently
and supplies the same instructions through `--append-system-prompt` on every
visit. Provider observations in the native fixture establish that those fresh
instructions reach resumed requests.

Corrected 2026-12-20: admission no longer checks the Codex conversation's initial
instructions, which refused a conversation started from the ChatGPT app. The
launch supplies the approved instructions to every harness, for Codex through its
requirements file where a conversation can lack them
([ADR 0008](0008-selected-native-and-git-checkpoints.md)). The approved digest
in the trusted launch stays invariant within an execution.

[ADR 0102](0102-claude-code-has-its-file-tools-subagents-and-the-repositorys-instructions.md)
(2026-12-19) replaces Bash as the only tool below: Claude Code also has its
file and search tools and foreground subagents, and reads the repository's
`CLAUDE.md`. Background tasks stay disabled.

Claude receives fixed foreground Bash tools, an empty MCP configuration and
fresh explicit hook settings. User/project/local settings sources are excluded.
Fresh onboarding preferences approve only the workload's placeholder API key and
selected workspace. Settings under private `/tmp` and preferences generated in
the native home are excluded from the selected transcript checkpoint. Historical
permission fields remain opaque; the destination supplies its own fixed native
permission mode. Claude currently accepts a bounded model selection and rejects
administrator options that would otherwise be interpreted as Codex TOML.

For Codex, gate input and inspect the selected journal for its completed final
turn, compatible instructions and resolved supported tools. Then request native
quit and observe the process exit. For Claude, fixed `UserPromptSubmit`,
`PreToolUse`, `PostToolUse` and `Stop` hooks report the exact native UUID, project
path and foreground Bash lifecycle to the supervisor. A submitted prompt clears
prior completion. The supervisor counts accepted attachment writes and binds
completion to the input generation at prompt submission. A prior Stop cannot
satisfy a move after more input was accepted, even if the next prompt hook has
not arrived yet.

[ADR 0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md)
(2026-12-19) replaces the strict transcript validation described below and in
the amendments: rows that don't bear on the last turn are kept and decide
nothing.

Claude quiescence requires both a matching Stop observation with no pending
supported tools and a settled selected transcript. Transcript validation checks
the pinned primary chain, paired foreground Bash calls/results and a final
assistant leaf. It rejects incomplete, foreign, unrecovered API-error and unsupported native
records. A successful Stop summary is validated when present, but is optional:
controlled shutdown can follow the hook before the client appends that summary.
The proven native resume accepts the resulting transcript. Native background
tasks, subagent state, compaction and interrupted turns are outside this contract.
Prompt suggestions and native background-task support are disabled for this
selected foreground workflow.

Use controlled PTY process-group shutdown after Claude completion. The tested
quit input sequence became a literal user prompt in the pinned client and did
not provide a reliable shutdown operation. Controlled shutdown avoids submitting
another conversation turn. It can leave optional trailing native metadata absent;
the post-stop checkpoint validator must still accept the actual selected state.

Hooks, journals and the worker control socket are accessible to the workload.
They supply cooperative completion hints, never authorization, accounting
receipts or proof that every writer stopped. Missing or inconsistent observations
block a graceful move. A workload can tamper with them and make the execution
unavailable, or misreport its own activity. After native quiescence, the placement
revokes authority and independently fences the entire container before capture,
as specified in ADR 0010. Processes that escape the PTY process group remain
covered by that runtime fence. Forced cancellation continues to revoke first.

Use Codex `--sandbox danger-full-access --ask-for-approval never` inside the
managed worker. The actual tool fixture failed in Codex's inner bubblewrap
sandbox because the worker's kernel did not permit the required unprivileged
user namespaces. The confinement boundary is the independently controlled outer
container: non-root identity, read-only root filesystem, bounded writable state,
dropped capabilities, no privilege escalation, and enforced network access through
the gateway. The worker has no host Docker socket, host repository bind or
Kubernetes credentials. This flag choice does not weaken the placement's outer
limits or permit checkpoint contents to select them. Claude's fixed
`bypassPermissions` mode uses the same outer confinement responsibility.

Corrected 2026-11-15: moved here from ADR 0006, which was removed. The
terminal transport is the supervisor's real PTY, not a prompt wrapper or an
app-server connection, so the stock client keeps its own interface. It keeps a
bounded output replay buffer and accepts one input attachment at a time, bound
to the active placement incarnation (`internal/nativepty/supervisor.go`,
`internal/session/profile/terminal.go`). A disconnect leaves the execution
running and its replay available; only explicit cancellation revokes and stops
it. Batch-only resume was rejected because it gives no interaction while the
session runs remotely, and a custom Sproozi chat UI because it adds a second
conversation representation to maintain. Terminal reconnect alone never
satisfies a move: the conversation and workspace round trip still applies.

## Alternatives and accepted tradeoffs

- A universal conversation representation would simplify shared parsing, but
  would replace opaque native history and require reimplementing each client's
  resume behavior. Two explicit adapters reuse placement mechanics while retaining
  independent native compatibility checks.
- Copying whole native homes would preserve more settings and indexes, but would
  transfer credentials and ambient configuration. Selected state requires fresh
  launch preparation and rejects unsupported records rather than guessing their
  meaning. It also excludes background and subagent continuity.
- Terminal text or provider `end_turn` alone is easy to observe, but does not
  establish persisted history or resolved tools. Claude needs lifecycle hints and
  a checked transcript. These checks remain conservative and workload-accessible;
  the independent container fence is still required.
- Reusing the previous Stop after an attachment write would reduce waiting, but
  races a queued prompt. The input-generation barrier can also block a move after
  an unfinished draft or a late terminal-probe reply. This accepts false refusals
  until a new completed turn rather than interpreting terminal keystrokes as a
  reliable native lifecycle protocol.
- Retrying quit keystrokes would keep a nominal graceful-exit path, but the tested
  sequence changed native conversation history. Claude uses controlled shutdown
  after completion and preserves the selected transcript instead.
- Enabling kernel namespaces or giving the worker more privileges could restore
  Codex's inner sandbox. That would couple launches to extra kernel/runtime setup
  and change the enforced worker boundary. The selected deployment keeps its
  outer restrictions and records the absence of a second sandbox layer.

## Evidence, limits and revisit conditions

The stock Claude fixture passed genuine Bash execution, a held post-tool provider
request, input rejection during that held turn, detach/reconnect to the same live
PTY process, actual Stop hooks, controlled shutdown and fresh-home interactive
resume with the same UUID and conversation facts. The adapter tests retain exact
captured bytes and digests, including the final transcript without an optional
Stop summary. A failed diagnostic displayed an answer and emitted Stop while its
assistant row was absent; the continuity check rejected that state. Display and
hooks therefore remain insufficient without the native transcript.

Unit and race tests cover launch validation, hook identity, pending tools, stale
input generations, executable pinning and supported native state. Checkpoint tests
cover explicit discriminators, legacy Codex decoding and selected Claude restore.
The final dedicated enforcing-CNI Kind proofs passed for both pins using the
current native image. Claude preserved the same UUID through three native TUI
turns, real Bash execution and Git restoration across Docker/Kubernetes/Docker;
eight deterministic Messages requests matched 320 sealed units. Both clients
passed denied capability/direct-HTTP probes on each placement. The Codex proof
also exercised graceful held-turn movement, forced cancellation and conservative
immutable accounting replay. See [recorded acceptance](../../test/acceptance/reports/verified-session-mobility.md).
These proofs do not establish paid-provider, background/subagent or compacted
history compatibility.

Revisit pins only with renewed native TUI, tool, checkpoint and placement evidence.
Revisit Claude instruction validation if a supported native format records the
approved instruction contract. Revisit input-generation refusals if the client
provides a supported lifecycle/attachment protocol that removes the queued-input
race. Broaden background, subagent, compaction or native-option support only with
its own completion and selected-state proof. Revisit the inner Codex sandbox when
the supported kernel can run it without weakening outer confinement. Revisit
controlled Claude shutdown if a supported native quit mechanism preserves history
and reliable completion under the managed terminal protocol.

Implementation lives in [native kind selection](../../internal/harness/native_kind.go),
[trusted launch](../../internal/harness/native_launch.go),
[checkpoint transfer](../../internal/checkpoint/artifact.go),
[Claude state validation](../../internal/harness/claude_state.go),
[native supervisor](../../cmd/native-session/main.go),
[Claude lifecycle observation](../../cmd/native-session/claude.go) and
[launch arguments](../../cmd/native-session/launch.go).
The public [Claude native fixture](../../hack/verify/claude-session.py) and
[Codex TUI fixture](../../hack/verify/native-tui.py) preserve the prerequisite checks.
Current support and configuration belong in the
[harness reference](../reference/harnesses.md),
[runtime reference](../reference/agentruntime.md) and
[native command guide](../../cmd/native-session/README.md).
Official [Claude hooks](https://code.claude.com/docs/en/hooks),
[Claude CLI options](https://code.claude.com/docs/en/cli-reference) and
[Codex security](https://learn.chatgpt.com/docs/security) describe the upstream
mechanisms; current upstream documentation does not replace empirical evidence
for these older pinned client versions.

A successful graceful completion acknowledgement is retained by the placement
before it relies on stopped Claude state during recovery. A terminated container
or settled transcript alone cannot recreate that acknowledgement. Losing the
reply before it is persisted makes graceful movement unavailable, even when the
native turn may have completed; forced cancellation can still establish the
physical fence and seal existing accounting. This costs availability to avoid
claiming a completed conversation from unexpected process death. Revisit with a
trusted durable supervisor completion receipt if that ambiguity becomes common.

A live Claude return move exposed a recovered native `api_error` history row from
a gateway 429 reservation response. The following assistant reply and Stop were
valid, but the transcript adapter had treated every system row as a Stop summary.
The adapter now dispatches that captured, bounded retry shape explicitly and
clears its candidate leaf until a later successful assistant reply. Unknown
system/error shapes and a transcript ending at the retry remain incompatible.
The exact native transcript is retained as a regression fixture. Anthropic input
and cache use are unknown before inference, so the gateway reserves remaining
capacity conservatively; concurrent auxiliary calls can receive 429 and retry.
This fix preserves that budget boundary rather than relaxing reservations.

## Later clarification (2026-11-14)

Managed Claude Code sessions now always have the `sproozi` control connection
and receive named MCP servers ([ADR 0001](0001-mcp-capabilities-through-shared-gateway.md),
clarification of the same date). The foreground Bash-only contract above made
any MCP call fatal to completion: the `PreToolUse` hook for
`mcp__sproozi__diagnose` was refused, and the transcript adapter rejected the
`tool_use` row, so the session could neither stop gracefully nor move.

The supported tool set is now foreground Bash plus tools of a configured MCP
server, named `mcp__<server>__<tool>`. Sproozi server names contain no
underscore, so the server part is unambiguous. The lifecycle pairs an MCP call's
`PreToolUse` and `PostToolUse` by tool ID and name exactly as it pairs Bash, so
an MCP call still running blocks `Stop` and the stop, and reports
`pending_tools`. The transcript adapter pairs the `tool_use` row with its
`tool_result` row as for Bash; an MCP result records the server's content
rather than Bash's `interrupted` flag. Hook progress rows must name the tool
that started.

Capturing the stock client showed that a failed call never reports
`PostToolUse`. A Bash command that exits non-zero, or an MCP tool that returns
an error, reports `PostToolUseFailure`, and its transcript result has
`is_error` and an `Error: ` text. The earlier contract therefore also left a
failed Bash command pending for ever. The supervisor now hooks
`PostToolUseFailure` and settles the call when `is_interrupt` is false, and the
adapter accepts that failed result shape. An interrupted call stays pending and
an interrupted result stays unsupported.

The `Skill` tool is supported too, for the skills the supervisor installs: the
profile plugin's skills (`profile:<name>`) and the sproozi plugin's
`sproozi:sproozi-access`. A session that used a skill could otherwise neither
stop nor move. Its hooks pair like any other call. In the transcript the call
names only the skill, its result reads `Launching skill: <skill>` with a
successful `commandName` of that skill, and Claude Code then adds a row marked
`isMeta` whose `sourceToolUseID` is the call and whose text begins `Base
directory for this skill: `, followed by one `command_permissions` attachment.
The call settles only when that row arrives. A skill from anywhere else, a call
with arguments, a failed call, any other `isMeta` row and a
`command_permissions` attachment anywhere else stay unsupported, because none
was captured. Background tasks, subagents, compaction and every other native
tool remain unsupported.

A Claude Code task launch passes the task as the one positional prompt, after
`--`, so a task that starts with a dash stays text. The pinned client's
`UserPromptSubmit` payload carries the submitted `prompt`. The supervisor
compares it with the task and keeps only whether they matched. Completion then
requires that the completed turn is the one the task's prompt started: a `Stop`
after any other prompt does not count, a resumed conversation alone never
completes a task launch, and a task launch is never turnless. This is the
counterpart of Codex's check for the task text in its new completed turn. The
hook is still a workload-accessible hint; the placement's fence, capture and
finalized usage are unchanged. The task's result is the text of the reply at the
transcript leaf the checkpoint selected; Claude Code's `(no content)` marker
reads as an empty answer.

The pinned client (2.1.318) also writes a `tools-used` metadata row once a
conversation uses a tool, which the adapter had rejected, so any tool use made
a pinned transcript uncapturable. The adapter accepts that row when it lists
only supported tools. Evidence: the stock pinned client ran in its terminal
with the managed tools, settings and hooks against a local provider and a
local MCP server, and was stopped by killing its process group after `Stop`.
One turn ran Bash and an MCP tool, a second had both calls fail, and two more
loaded a profile skill and `sproozi:sproozi-access`. The captured transcripts
and hook payloads, with host paths replaced and opaque context elided, are
fixtures in `internal/harness/testdata` and `cmd/native-session/testdata`;
`hack/verify/claude-transcripts` regenerates them. The transcript adapter selects their final
leaf, and replaying the hooks completes the task's turn only for the matching
task. A Claude Code remote executor now accepts tasks (ADR 0057, "Claude
tasks on the cluster"); a Kind run of one end to end is still to be recorded.

Corrected 2026-12-09: Claude Code 2.1.337 writes an `api-request-route`
metadata row before each request, naming the request's `provider` and
`credential`. The adapter rejected it as a broken primary chain, so after a
completed turn the supervisor reported `journal_primary_chain_invalid` and
`sproozi stop` waited until it timed out. The `Stop` hook itself arrived and
was accepted. The adapter now accepts the row when the provider is
`anthropic` (the gateway's route, with Claude Code's own sign-in, `login`, or
the placeholder `key`) or `customEndpoint` (the transcript capture's local
provider). A cloud provider or any other credential stays unsupported. The
row is metadata outside the primary chain and grants nothing. The pinned
2.1.337 fixtures replace the 2.1.318 hook fixtures. The 2.1.318 transcripts
stay as regression fixtures, because checkpoints that client captured must
still restore after the pin moves. Evidence: `make verify-claude-remote-kind`
with 2.1.337 timed out at the first stop before the change, as CI did on the
Renovate bump. The sandbox's `native-session status` showed the accepted
`Stop` and the rejected transcript.

Corrected 2026-12-19: with newer models, such as Claude Sonnet 5.5, Claude Code
2.1.348 writes two more context attachments. `deferred_tools_delta` names the
MCP servers still connecting and the tools that came or went, and
`deferred_tools_record` keeps those tools' definitions. The adapter refused
both, so a finished task ran until its deadline, and an interactive session
whose first prompt came before its MCP server connected could not be stopped.
Both are now accepted as context: they neither answer a turn nor settle a tool.
`TestStockClaudeCompletesATask` runs the agent image's client through a task on
each current model. Any other unknown attachment is still refused.

An unattended task also has to start. In a fresh home Claude Code 2.1.318 and
2.1.325 show a confirmation of `bypassPermissions` mode before submitting the
launch's prompt, and nobody answers it on a remote task. They ignore and drop
the `bypassPermissionsModeAccepted` preference the supervisor writes; they read
`skipDangerousModePermissionPrompt` from the `--settings` file. The managed
settings now set it, beside the hooks. This accepts nothing the launch did not
already choose: `bypassPermissions` is the fixed mode, and the outer container
and gateway stay the confinement. `hack/verify/claude-transcripts/capture.py
--check` types nothing into the terminal; before the change it stopped at the
confirmation on both versions, and after it each scenario's task was
submitted and its turn completed. The preference stays for the older clients
the movement proofs recorded. The local Docker home runs the same supervisor.
Ordinary Claude Code AgentRuns (ADR 0054) run `--print` with
`--dangerously-skip-permissions`, which shows no confirmation:
`make verify-harness-process` completes in a fresh home with both versions.

Corrected 2026-12-14: before Codex 0.174, `codex exec` ignored the configured
approval policy and never asked for approval. From 0.174 it uses that policy,
whose default asks a person. Nobody can answer in `exec`, so
it cancels the call ("interactive approval is unavailable in exec mode"). An
ordinary Codex AgentRun's MCP tool call failed this way, and the run exited 1.
The managed launch above already passes `--ask-for-approval never`, so it
doesn't depend on the default. Administrator-owned `codex exec` launches now pass
`-c 'approval_policy="never"'`: the MCP and SRE examples, the Kubernetes MCP
reference and the Kind fixture. `codex exec` doesn't accept
`--ask-for-approval`. This restores the earlier behaviour. It grants no new
gateway route or credential: the AgentPolicy still decides each request at
the gateway, and the outer container is still the confinement. A stock
`codex exec` against the Kind fixture provider failed its MCP call on 0.174.0
and 0.177.1 and passed on 0.173.0. With the setting, 0.177.1 passed.

Also corrected 2026-12-14: from 0.176, Codex omits each skill's description
from the skill list it sends the model, keeping only the name and path. The
description is what tells the model when to use `sproozi-access` or a profile
skill. The managed launch now passes
`-c features.omit_skill_descriptions=false`, which restores the earlier list,
and a user's `-c` may not override it. `TestStockCodexLoadsTheSprooziIntegration`
failed on 0.176.0, 0.177.0 and 0.177.1 without it and passes on 0.167.0,
0.173.0 and 0.177.1 with it; older clients ignore the key. The descriptions
come from the profile and Sproozi's own skill, which the sandbox already
holds, so nothing new leaves it.

We considered keeping MCP out of managed Claude sessions, which would break the
control connection's `diagnose` and every granted server, removing `Skill`
from the launch's tools, which would hide the profile's skills and
`sproozi-access`, and accepting any
tool name, which would admit subagents and background work whose state the
checkpoint does not carry. We also considered binding the task to the first
prompt of the visit without reading its text, which a stray earlier prompt
could satisfy. Revisit if Claude Code changes its MCP tool naming, stops
reporting failed calls through `PostToolUseFailure`, changes how a skill's
instructions are recorded, or drops `prompt` from `UserPromptSubmit`; the unit tests and the captured fixture in
`internal/harness/testdata` fail first.
