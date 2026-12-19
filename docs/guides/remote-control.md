# Control a session from your phone or browser

Some agents let you follow and prompt a running session from their vendor's
phone app or website. Sproozi switches this on for one session at a time. The
agent still runs in its sandbox, and its terminal keeps working.

Claude Code and Codex support it. Sproozi refuses it for an agent that doesn't,
and says so. The two differ:

| | Claude Code | Codex |
| --- | --- | --- |
| Where you open it | The Claude app or claude.ai/code | The ChatGPT app, under Codex |
| How | A link for each session | Pair your phone once with a code; the session then appears in the app |
| A session that already runs | `sproozi remote ID` switches it on | Only if you started or resumed it with `--remote` |

## Before you start

- The agent must use its own sign-in, not a key or token that Sproozi holds:
  `sproozi init --harness claude-code --sign-in`, or the same with
  `--harness codex`. See
  [the agent's own sign-in](local-sessions.md#the-agents-own-sign-in).
- Your account must include the vendor's remote control. For Claude Code that
  is a claude.ai subscription, and an organisation can turn it off.
- For Codex, your ChatGPT account must allow sign-in with a device code. If
  that sign-in fails, turn it on in ChatGPT under **Settings**, **Security**. A
  workspace's administrator may have to allow it.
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

The command starts the session, waits until the agent has connected, prints how
to open it, with a QR code, and returns. The session's name there is the
repository and the start of the session's ID.

- **Claude Code:** open the link in the Claude app or a browser.
- **Codex:** the first time, open **Codex** in the ChatGPT app, then
  **Settings**, then **Pair new device**. Scan the QR code or enter the code. A
  phone that you paired before doesn't need the code.

Treat a pairing code as a password until it expires: whoever enters it can
control the session.

If the agent isn't signed in yet, the command opens its terminal. Sign in as
the message says: for Claude Code, type `/login`; for Codex, choose **Sign in
with Device Code**. Remote control then comes on by itself. Press Ctrl-] to
leave the terminal, and the command prints how to open it.

## Switch it on for a running session

```sh
sproozi remote          # the only running session, or a choice
sproozi remote 3f2b     # this session
sproozi remote --cluster
```

Run it again to see Claude Code's link again, or to get a new pairing code for
Codex. A Codex session that you started without `--remote` can't be switched
on while it runs. Stop it, then continue it with remote control:

```sh
sproozi stop 3f2b
sproozi resume 3f2b --remote
```

If you have typed something in the agent's
terminal and not sent it, it stays there. If Claude Code's footer says `draft
stashed` instead, press Ctrl-S to bring it back.

## Switch it off

```sh
sproozi remote 3f2b --off
```

The command gives the agent two seconds to disconnect. The gateway then refuses
the agent's remote-control requests and cuts an open connection. The session
keeps running. Stopping the session also switches it off. A session that you
resume or move starts with it off; use `sproozi resume ID --remote`, or for
Claude Code `sproozi remote ID`.

## What to know

- The conversation goes to the vendor's remote-control service while it is on.
- Anyone who is signed in to the same account can prompt the agent. The
  session's policy and allowance still apply.
- A phone paired with Codex can also run commands and read and write files in
  the sandbox. Pair only your own phones.
- An agent that uses your own sign-in can already use that account. Codex's
  remote control gives it one more way to send the sign-in token out: to a phone
  paired with its device.
- While it is on, the agent itself can also add devices to your ChatGPT
  account's list, normally at most eight each time the session runs, and make
  pairing codes for them. They all have this session's name. Sproozi doesn't let
  it list or remove your other devices, read your other conversations, or send
  prompts to another of your machines. If the list
  has a device with a session's name that you don't expect, remove it in the
  ChatGPT app.
- Sproozi can't read what Codex and the phone exchange. Its log has only that
  a connection was opened.
- The ChatGPT app lists a device for each Codex session that your login had
  open with remote control at the same time. A later session uses one of them
  again, so you don't pair again.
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
