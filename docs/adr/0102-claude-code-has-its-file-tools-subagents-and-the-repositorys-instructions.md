# 0102: Claude Code has its file tools, foreground subagents and the repository's CLAUDE.md

Status: accepted
Date: 2026-12-19

Changes [ADR 0011](0011-native-session-compatibility-and-completion.md)'s fixed
foreground Bash tools, and the sentence of
[ADR 0025](0025-managed-harness-integration-and-diagnose.md) that repository
`CLAUDE.md` is never loaded. Relies on
[ADR 0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md).

## Problem and constraints

An agent in a session should work as it does on the person's own machine. A
managed Claude Code had only Bash and skills, so it edited files with shell
commands and could not look at a picture or hand work to a subagent. It never
saw the repository's `CLAUDE.md`, though Codex and Copilot read their
instruction files. `/usage` showed nothing in a session without remote control.

ADR 0011 limited the tools because a stop could not account for the state of
others. Since ADR 0099 a stop needs only evidence that nothing runs, and the
lifecycle hooks pair every tool's start and end.

A repository is untrusted. Its files must not change the launch: not its model
address, hooks, permissions, plugins or MCP servers.

## Decision

**Tools that end within their turn.** Sessions and tasks have Bash, Skill,
Read, Edit, Write, NotebookEdit, Glob, Grep and Agent
(`harness.ClaudeTools`, which the launch and the supervisor both use).

**A subagent's hooks say nothing of the turn.** It runs within the `Agent` call
that started it, and that call's own start and end hold the turn. The supervisor
ignores every hook that names a subagent. Its API error in particular doesn't
end the main agent's turn, and can be reported after the `Agent` call ended.

**No worktree of a subagent's own.** A checkpoint leaves out a repository nested
in the workspace, so a subagent's files there would be lost at a stop. A
`WorktreeCreate` hook refuses it, and the agent reads why and how to go on: the
subagent then works in the workspace. Claude Code also makes a worktree for
`isolation: "remote"`, so that is refused too.

**Nothing in the background.** `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS` stays set.
With it the client runs a subagent in the foreground whatever the model asks
for, a fork included, refuses a background command and ignores Ctrl+B.
`CLAUDE_CODE_DISABLE_AGENT_VIEW` is set too: `/background` would move the session
to a process of its own, which a stop can't save. Scheduled
wake-ups, questions to the person, web tools and sending files stay out of the
list: a stop would lose a wake-up, and an open question would hold a stop
without saying why.

**The repository's instructions, and nothing else of its configuration.** Every
setting source stays off. The launch names the workspace with `--add-dir` and
sets `CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD`, which loads `CLAUDE.md`,
`.claude/CLAUDE.md`, `.claude/rules` and what they import from inside the
workspace. The launch's preferences decline imports from outside it. Otherwise
Claude Code asks about them before the first prompt, which a task can't answer.
This is no boundary: Claude Code follows a `CLAUDE.md` or `.claude` that is
itself a link out of the workspace. It reads nothing there that the agent's tools
couldn't; the sandbox is the boundary.

**Precise traffic switches for a person's own sign-in.**
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` also stops `/usage`. An interactive
session with its own sign-in instead turns off telemetry, error reports and the
marketplace download, as a session that may have remote control already did. A
task, or a session whose key the gateway holds, keeps the one switch.

**Hook reports up to 64 MiB.** `PostToolUse` carries an edited file as it was
before, or a PDF that was read. Past the earlier 4 MiB the report failed, and a
task never completed.

## Alternatives

- **The `project` setting source.** It also runs the repository's hooks and
  applies its `env` and `disableAllHooks`, which switch off Sproozi's hooks.
- **Put the text of `CLAUDE.md` in the system prompt.** Sproozi would have to
  repeat Claude Code's imports, rules and order.
- **Every tool the client has.** Background work, questions and web access each
  need a rule for stops, deadlines or limits first.
- **Keep a subagent's transcript.** The parent's has its report, and the client
  resumes without the rest.

## Consequences and limits

- A subagent's own transcript, and the file copies behind `/rewind`, are not in
  a checkpoint. After a resume or a move the conversation is whole, but those
  files can't be rewound.
- A picture or PDF that the agent reads is stored twice in the conversation as
  base64, about 2.8 times its size: a 5 MB PDF takes 14 MB and a 12 MB one 34 MB.
  Each time it is read counts again towards the checkpoint limit
  (`local.maxCheckpointBytes`). A conversation over the limit can't be saved, so
  its stop fails.
- A task that edits a file over about 64 MiB doesn't complete.
- `CLAUDE.local.md`, a `CLAUDE.md` in a subdirectory, and the repository's
  skills, commands and agents are not loaded, unlike on the person's machine.
- `CLAUDE.md` is untrusted text in the model's context, after Sproozi's. It can
  mislead the agent as any file it reads can, and grants nothing.
- With the precise switches Claude Code asks for a few more things at start.
  The gateway refuses them, and the client goes on (`claudeOrdinaryRefusals` in
  the tests lists them).
- A session made before this has the tools and `CLAUDE.md` from its next resume.
  The agent image decides: an executor or service with this change starts an
  older image as that image launches Claude Code.
- Codex and Copilot still load the repository's own configuration, hooks and MCP
  servers inside the sandbox ([harness reference](../reference/harnesses.md)).

Revisit when background work, questions or web access get their rules, or if
Claude Code can load a project's skills and agents without its settings.

Evidence, with the installed client: `TestStockClaudeOutlivesAFailedSubagent`,
`TestStockClaudeRefusesASubagentsWorktree`,
`TestStockClaudeResumesWithWhatItsAgentWrote`,
`TestStockClaudeUsesItsToolsUnderRemoteControl`,
`TestStockClaudeRequestsWithAGatewayKey`, `TestStockClaudeToolsHoldAStopAndResume`
for each tool, `TestStockClaudeStartsNothingInTheBackground`,
`TestStockClaudeCompletesATaskWithItsTools`,
`TestStockClaudeReadsARepositorysInstructionsOnly`,
`TestStockClaudeResumesAnEarlierSessionWithTheNewTools` and
`TestStockClaudeShowsUsageWithoutRemoteControl`.

Implementation: [launch](../../cmd/native-session/claude.go) and
[tools](../../internal/harness/claude_state.go).
References: [harnesses](../reference/harnesses.md#managed-interactive-sessions).
