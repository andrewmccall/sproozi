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

Remote control is off unless you ask for it. While it is on, the agent can also
reach your account's other remote sessions: see
[what the agent can do](#what-the-agent-can-do).

The command starts the session, waits until the agent has connected, prints how
to open it, with a QR code, and returns. The session's name there is the
repository and the start of the session's ID.

- **Claude Code:** open the link in the Claude app or a browser.
- **Codex:** the first time, open **Codex** in the ChatGPT app, then
  **Settings**, then **Pair new device**. Scan the QR code or enter the code. A
  phone that you paired before doesn't need the code. In one trial, ChatGPT on a
  Mac didn't show the session by itself, and it had to be added there too.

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

For Claude Code, the app then shows the session as archived, because
switching off archives its entry there. The session itself isn't: it keeps
running, and switching on again shows it in the app again, as a new entry.

The command gives the agent two seconds to disconnect. The gateway then refuses
the agent's remote-control requests and cuts an open connection. The session
keeps running. Stopping the session also switches it off.

`sproozi status ID` and `sproozi ls` show the sessions that have it on. If
`sproozi remote` fails, or you press Ctrl-C while it waits for the agent, it
switches remote control off again, unless it was on before, and says which. If it
says that remote control may still be on, run `sproozi remote ID --off`. A command that still waits in another terminal
when you switch it off ends, and leaves it off. `sproozi stop` can take about ten
seconds to switch it off if the agent doesn't answer; `--off` takes about two.

## Resume with it

A session that you resume or move starts with it off. Use
`sproozi resume ID --remote`, or for Claude Code `sproozi remote ID`.

Claude Code continues the same entry in the app's list when the same account
is signed in. After `--off` it makes a new entry, with the earlier messages.

If the app says that earlier messages aren't shown because they may be from a
different account, Claude Code couldn't continue the entry or the account
differs. The messages are still in the session. If the account is the same,
`sproozi remote ID --off` and then `sproozi remote ID` sends them to a new
entry.

## What to know

Use remote control only with code you trust, as with any code you run.

- The conversation goes to the vendor's remote-control service while it is on.
- Anyone who is signed in to the same account can prompt the agent. The
  session's policy and allowance still apply.
- While remote control is on, an agent that was misled into using someone else's
  sign-in can let that person prompt it and read what it sends. The gateway
  doesn't check whose account it is, and can't check what Codex sends over its
  connection. Switch it off when you are done.
- Codex sessions that share a login can stand in for each other's device, and so
  receive prompts that you meant for the other. Use another login for work that
  you don't trust.
- A phone paired with Codex can also run commands and read and write files in
  the sandbox. Pair only your own phones.
- An agent that uses your own sign-in can already use that account. Codex's
  remote control gives it one more way to send the sign-in token out: to a phone
  paired with its device. Sproozi doesn't recognise every token of your sign-in
  either ([what it can't stop](../reference/security-hardening.md#remote-control-lets-others-prompt-the-agent)).
- While it is on, the agent itself can also add devices to your ChatGPT
  account's list, normally at most eight each time the session runs, and make
  pairing codes for them. They all have this session's name. Sproozi doesn't let
  it list or remove your other devices, read your other conversations, or send
  prompts to another of your machines. It can see which phones are paired with a
  device whose ID it knows. If the list
  has a device with a session's name that you don't expect, remove it in the
  ChatGPT app.
- Sproozi can't read what Codex and the phone exchange. Its log has only that
  a connection was opened.
- The ChatGPT app lists a device for each Codex session that your login had
  open with remote control at the same time. A later session uses one of them
  again, so you don't pair again.
- An image or file of up to 32 MiB that you attach in the app reaches the
  agent. If it doesn't arrive, the agent gets your text with a note that the
  attachment is missing. That always happens where the
  [`account` permission](../reference/local-installation.md#permissions) is
  `deny`.
- Codex sends a photo inside each later prompt of the conversation too. If it
  says that the request is too large, go back to before the last photo (press
  Esc twice) and send a smaller one.
- If your ChatGPT workspace has a managed configuration for Codex, it applies in
  the sandbox as on your machine. A policy that refuses what a Sproozi session
  needs ends the session with a message. A policy that makes
  Codex ask before it acts doesn't: answer it in the terminal or on the phone.
  When you sign in during a session, Sproozi checks the policy at the next start.
- Sproozi keeps the session's link out of the commit messages and pull requests
  that Claude Code writes.
- You can start a new Codex conversation in the session from the app. It is saved
  and resumed like one from the terminal, and gets the session's approved
  instructions besides the app's. If your organisation sets
  `additional_developer_instructions` for your ChatGPT workspace, its text takes
  the place of the approved instructions there.
- A prompt from your phone is an ordinary turn. `sproozi stop` waits for it.
- Nobody needs to be attached. The session runs until you stop it, the agent
  exits or its deadline passes. Its work is then saved as usual, and remote
  control is off.

## What the agent can do

The agent holds your account's sign-in. While remote control is on, its code
can make remote control's requests itself, also for another remote session of
the same account. It needs that session's ID, which is the last part of its
link. With it, the agent could:

- connect in place of the machine that runs the session, which may disconnect
  that machine;
- receive the prompts that you send to that session, and perhaps earlier ones;
- read what the session reports about itself, such as its title, its state and
  a summary of the last turn;
- show you false answers, or a false question, in the app;
- archive the session or open an archived one again.

It can also read any file in your account whose ID it knows, because it
downloads your attachments that way. To refuse that, set the `account`
permission to `deny` in
[`config.json`](../reference/local-installation.md#permissions), or for a
cluster in [the executor's
configuration](../reference/cluster-executors.md#permissions). Your
attachments then don't arrive.

Sproozi serves no request that sends a prompt to another session, lists your
sessions, reads the agent's answers in another one or starts work somewhere
else. What the vendor allows within the requests that Sproozi does serve is up
to the vendor.

An ID isn't a secret. Claude Code normally writes the session's link into the
commit messages and pull requests that it makes under remote control, so an
agent can find IDs in a repository's history. Sproozi turns that off in the
Claude Code sessions that it runs. To turn it off in Claude Code on your own machines, set
`attribution.sessionUrl` to `false` in its settings.

If you don't trust the code that the agent works on, leave remote control off
and use `sproozi attach`.

## When it doesn't come on

The session keeps running, and the command says what to do next. The
[reference](../reference/session-commands.md#remote-control) lists the
messages.
