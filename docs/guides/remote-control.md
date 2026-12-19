# Control a session from your phone or browser

Some agents let you follow and prompt a running session from their vendor's
phone app or website. Sproozi switches this on for one session at a time. The
agent still runs in its sandbox, and its terminal keeps working.

Claude Code supports it. Sproozi refuses it for an agent that doesn't, and says
so.

## Before you start

- The agent must use its own sign-in, not a key or token that Sproozi holds:
  `sproozi init --harness claude-code --sign-in`. See
  [the agent's own sign-in](local-sessions.md#the-agents-own-sign-in).
- Your account must include the vendor's remote control. For Claude Code that
  is a claude.ai subscription, and an organisation can turn it off.
- For a session in a cluster, the cluster's administrator must
  [offer it](../reference/cluster-executors.md#remote-control).

## Start a session with it

```sh
sproozi run --harness claude-code --remote
```

In a cluster, add `--cluster` and the options your cluster needs:

```sh
sproozi run --cluster --repository NAME --harness claude-code --remote
```

The command starts the session, waits until the agent has connected, prints a
link and a QR code, and returns. Open the link in the Claude app or a browser.
The session's name there is the repository and the start of the session's ID.

If the agent isn't signed in yet, the command opens its terminal. Sign in as
the message says; for Claude Code, type `/login`. Remote control then comes on
by itself. Press Ctrl-] to leave the terminal, and the command prints the link.

## Switch it on for a running session

```sh
sproozi remote          # the only running session, or a choice
sproozi remote 3f2b     # this session
sproozi remote --cluster
```

Run it again to see the link again. If you have typed something in the agent's
terminal and not sent it, it stays there. If Claude Code's footer says `draft
stashed` instead, press Ctrl-S to bring it back.

## Switch it off

```sh
sproozi remote 3f2b --off
```

The command gives the agent two seconds to disconnect. The gateway then
refuses the agent's remote-control requests. The session keeps running.
Stopping the session also switches it off.

## Resume with it

A session that you resume or move starts with it off. Use
`sproozi resume ID --remote` or `sproozi remote ID`.

Claude Code continues the same entry in the app's list when the same account
is signed in. After `--off` it makes a new entry, with the earlier messages.

If the app says that earlier messages aren't shown because they may be from a
different account, Claude Code couldn't continue the entry or the account
differs. The messages are still in the session. If the account is the same,
`sproozi remote ID --off` and then `sproozi remote ID` sends them to a new
entry.

## What to know

- The conversation goes to the vendor's remote-control service while it is on.
- Anyone who is signed in to the same account can prompt the agent. The
  session's policy and allowance still apply.
- A prompt from your phone is an ordinary turn. `sproozi stop` waits for it.
- Claude Code adds the session's link to commit messages and pull requests that
  it writes while remote control is on. Remove it if you don't want to publish
  it.
- Nobody needs to be attached. The session runs until you stop it, the agent
  exits or its deadline passes.

## When it doesn't come on

The session keeps running, and the command says what to do next. The
[reference](../reference/session-commands.md#remote-control) lists the
messages.
