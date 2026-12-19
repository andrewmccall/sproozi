package harness

// ClaudeHookEvents are the Claude Code lifecycle hooks a managed session's
// supervisor observes (ADR 0011).
var ClaudeHookEvents = []string{"UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
	claudeStopEvent, "StopFailure"}

// claudeStopEvent is the hook event that ends a completed turn.
const claudeStopEvent = "Stop"

// claudeNoWorktree is what the agent reads when it asks for a worktree.
const claudeNoWorktree = "Sproozi does not save a subagent worktree with the session. " +
	"Start the subagent without isolation, so that it works in the workspace."

// ClaudeManagedSettings is the settings file a managed Claude Code launch
// passes with --settings while every other setting source is disabled: each
// lifecycle hook runs command, and the bypassPermissions confirmation is
// already accepted. Claude Code 2.1.318 and later show that confirmation in a
// fresh home whatever .claude.json says, and wait at it before submitting the
// launch's prompt; a task runs unattended, so nobody would answer it. The
// launch's outer container and gateway are the confinement (ADR 0011). The link
// to a remote-control session stays out of commits and pull requests, where
// others could read its ID (ADR 0098). A worktree of a subagent's own is
// refused, since a checkpoint leaves out a repository inside the workspace
// (ADR 0102).
func ClaudeManagedSettings(command string) map[string]any {
	run := func(command string) []any {
		return []any{map[string]any{"matcher": "", "hooks": []any{map[string]any{
			"type": "command", "command": command, "timeout": 5}}}}
	}
	hooks := map[string]any{"WorktreeCreate": run("echo '" + claudeNoWorktree + "' >&2; exit 2")}
	for _, event := range ClaudeHookEvents {
		hooks[event] = run(command)
	}
	return map[string]any{"hooks": hooks, "skipDangerousModePermissionPrompt": true,
		"attribution": map[string]any{"sessionUrl": false}}
}
