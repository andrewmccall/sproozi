# Commands

The executable is `sproozi`. [Install the CLI](../guides/install.md) covers
Homebrew, downloads and source builds, and the
[local sessions guide](../guides/local-sessions.md) shows the commands in use.
[ADR 0037](../adr/0037-one-command-surface.md) records why the surface looks
like this.

A [session](../../GLOSSARY.md#session) is one agent conversation and its
workspace. It keeps its ID while it stops, resumes and moves. Each start or
resume is a new [execution](../../GLOSSARY.md#execution) with its own approval,
deadline, if it has one, and usage allowance. Knowing a session ID gives no permission to run it.

## Commands

`sproozi --help` (or `sproozi help`) lists the commands in three groups and
exits 0; `sproozi` with no command prints the same list to standard error and
exits 2. `sproozi help COMMAND` and `sproozi COMMAND -h` print one command's
usage, a short description and one line per flag. An unknown help topic fails.

| Group | Command | What it does |
| --- | --- | --- |
| Sessions | `run [PATH] [-- AGENT ARGS]` | Start an agent on a copy of the Git repository at `PATH` (default: the current directory) and connect the terminal to it. With `--cluster`, start the session in a cluster instead, from an approved repository or an uploaded `PATH`; with `--task`, submit a task there. |
| Sessions | `sessions`, `ls` | List sessions on this machine and in the cluster. Never starts the service. |
| Sessions | `status ID` | Show one session. |
| Sessions | `attach ID` | Connect the terminal to a running session; `Ctrl-]` detaches. With `--cluster`, a session in a cluster. |
| Sessions | `remote [ID]` | Switch on a running session's [remote control](#remote-control), and print the link, or the code that pairs a phone, and a QR code. `--off` switches it off. With `--cluster`, a session in a cluster. |
| Sessions | `stop ID` | Stop after the agent's current turn and keep the work. With `--cluster`, a session in a cluster. |
| Sessions | `resume ID [-- AGENT ARGS]` | Continue a stopped session where it left off, with a new deadline and allowance. With `--cluster`, a session in a cluster, which takes no agent arguments. |
| Sessions | `cancel ID` | Stop now and discard the session: it cannot be resumed, so the turns it completed are lost too. Cancelling a cancelled session succeeds. |
| Sessions | `rm ID` | Delete a stopped or cancelled session and its saved work, after a question in a terminal. With `--cluster`, a session in a cluster, also a pulled one. |
| Sessions | `recover ID` | Finish a start, stop, move or cancel that was interrupted; error messages name it when it applies. With `--cluster`, a session in a cluster. |
| Cluster | `move ID --local\|--cluster` | Move a running session after its current turn: `--local` brings it to this machine, `--cluster` sends it to a cluster. |
| Cluster | `pull ID` | Bring a stopped session from a cluster to this machine; `resume` then continues it. |
| Setup | `init` | Set up this machine: image, network, certificates, provider key and service. Run again to add an agent with `--harness` or to repair. |
| Setup | `doctor` | Check the installation without changing it. |
| Setup | `service status\|start\|stop` | Show, start or stop the background service. |
| Setup | `credentials set AGENT\|PROVIDER`, `credentials list` | Store or replace a gateway-held provider key or token (`codex` or `openai`, `claude-code` or `anthropic`; for `copilot`, the OpenAI key or the GitHub token, whichever it uses), or list which are stored. An agent set up with `--sign-in` has no key to set. Keys are never printed. |
| Setup | `images status\|prepare\|build` | Show or prepare the installation’s agent image, or explicitly build native and control images from source. |
| Setup | `certificates status\|renew\|rotate-ca\|replace-ca` | Show or maintain this machine's certificate authority. |
| Setup | `version`, `-v`, `--version` | Show the version and the release's agent image. |

Help does not list `service run`, which runs the service in the foreground;
`service start` does that for you.

## Conventions

- **Session IDs.** Every command that takes `ID` needs it, except `remote`, and accepts the full UUID or any
  unique start of it, as `sproozi ls` shows it (8 characters). A prefix that
  matches several sessions fails and lists them.
- **Output.** Commands print text. `--json` prints one indented JSON document
  instead, on every command except `attach` and `help`. With `--json`, an
  error is one JSON line on standard error instead, such as
  `{"error":"no Sproozi installation at DIR","next":"run \"sproozi init\" to
  set one up, or choose another with --root","exitCode":1}`. Flags may also
  come before the command: `sproozi --json ls` is `sproozi ls --json`.
- **Exit status.** 0 on success; 2 for a command line that cannot run as
  written (an unknown command or flag, a missing operand, a bad value); 1 for
  anything else. Every error is one line on standard error starting `error:`.
  A misspelt command, verb or flag gets `did you mean ...?`.
- **Checked first.** Flags are checked before anything is read or sent, so
  `sproozi run --harness bogus` fails with `--harness must be codex,
  claude-code or copilot` and touches nothing.
- **Retries.** Only a request whose outcome is unknown, such as a dropped
  connection, ends with `the outcome is unknown: check with "sproozi status
  ID", and to try again repeat the command with --operation OP`; `pull` says
  only `repeat the command`, which continues the same pull. For a
  session in a cluster, the `status` command carries the same `--cluster`,
  `--context` and `--namespace`. A refused request, such as a cluster's
  `conflict` or `denied`, an unknown session or a service that is not running
  has no retry hint: nothing was recorded, so run the command again as it is.
  Of the `stop`s that found a session on this machine already stopped, the
  service keeps only the latest operation, so repeating an earlier one after a
  `resume` stops the resumed session.
- **The service.** The service only needs to run while you use sessions, and
  it may not be running: that is normal, not a problem. `status`, `attach`,
  `remote`, `stop`, `resume`, `cancel`, `rm`, `move`, `pull` and `run` start it if it is
  stopped, and say so. `sessions` never does: a listing has no side effects,
  and this machine's sessions live in records only the service reads safely.
  It fails with `the Sproozi service is not running, so this machine's
  sessions can't be listed; start it with "sproozi service start" (run,
  attach, stop and resume start it too)`. `service status` says whether it
  runs; `service stop` prints `Stopped the Sproozi service.`, or `The Sproozi
  service was not running.` It stops the process that answers on the
  service's control socket, whether `service start`, a session command or
  `sproozi service run` in a terminal started it. A service that runs but
  can't list its sessions says why in `service start`, `status` and `stop`, and
  `service stop --leave-running` stops it. One that has the control socket but
  doesn't answer can't name its process, so `service stop` fails. On Windows it cannot stop
  the service; stop `sproozi service run` where it runs.
- **Plain names.** This machine is `local` everywhere: in `move --local`, in
  the `placement`, `ownership` and `executor` values, and in text output.

## Command flags

Each command accepts only the flags listed here; any other fails before
anything is read or sent. `-d` is short for `--detach`.

| Command | Flags |
| --- | --- |
| `run` | `--harness`, `--login`, `--detach`, `--remote`, `--allow-clipboard`, `--include-ignored`, `--max-duration`, `--cluster`, `--context`, `--namespace`, `--task`, `--task-file`, `--repository`, `--project`, `--json`, `--root` |
| `sessions` | `--cluster`, `--context`, `--namespace`, `--project`, `--json`, `--root` |
| `status` | `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `attach` | `--allow-clipboard`, `--cluster`, `--context`, `--namespace`, `--root` |
| `remote` | `--off`, `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `stop` | `--anyway`, `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `resume` | `--detach`, `--remote`, `--allow-clipboard`, `--max-duration`, `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `cancel` | `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `rm` | `--yes`, `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `move` | `--anyway`, `--local`, `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `pull` | `--context`, `--namespace`, `--json`, `--root` |
| `recover` | `--cluster`, `--context`, `--namespace`, `--json`, `--root` |
| `init` | `--harness`, `--model`, `--credential-file`, `--credential-stdin`, `--skip-credential-check`, `--token`, `--chatgpt`, `--sign-in`, `--login`, `--provider-url`, `--provider-ca-file`, `--instructions-file`, `--image`, `--build`, `--port`, `--no-service`, `--timeout`, `--json`, `--root` |
| `doctor` | `--check-provider`, `--json`, `--root` |
| `service` | `--leave-running`, `--json`, `--root` |
| `credentials` | `--credential-file`, `--credential-stdin`, `--skip-credential-check`, `--json`, `--root` |
| `images` | `--image`, `--build`, `--image-prefix`, `--image-tag`, `--platform`, `--push`, `--json`, `--root` |
| `certificates` | `--json`, `--root` |
| `version` | `--json` |

| Flag | Meaning |
| --- | --- |
| `--root PATH` | Installation directory. Without it: `$SPROOZI_ROOT`, else the root `init --root` recorded, else `~/.sproozi`. |
| `--harness NAME` | `codex`, `claude-code` or `copilot`. For `run`, defaults to the first agent set up; for `init`, the agent to add, default `codex`. |
| `-d`, `--detach` | Start or resume without connecting the terminal. Without a terminal on standard input, `run` and `resume` start the session and say they did not attach. A cluster task always runs detached and refuses it. |
| `--remote` | Start or resume with [remote control](#remote-control) on: wait until the agent has connected, print how to open it and return without connecting the terminal. Refused for a task and with `--json`. |
| `--off` | Make `remote` switch remote control off. |
| `--allow-clipboard` | Let the agent set this machine's clipboard through the terminal while attached. Off by default, because the agent is untrusted and text it puts on the clipboard runs when you paste it into a shell. Clipboard reads are dropped even with it: a read would send your clipboard to the agent. Refused with `--detach` and for a task, which attach no terminal. See [Attaching](#attaching). |
| `--include-ignored PATH` | Also copy this Git-ignored file into the session, on every visit. Repeatable. With `--cluster`, only for a `run` that uploads its `PATH`, and only into that upload. |
| `--max-duration DURATION\|none` | How long this run or resume may last, such as `8h`, or `none` for no deadline. Without it, a session uses its own earlier choice, else `maxDuration` in `config.json`, else no deadline. A session keeps the choice for later resumes. For `run --cluster`, the cluster's `maxDuration` caps it and refuses `none`; without it the cluster's `maxDuration` applies, or no deadline when the cluster sets none. A service or cluster executor older than this flag refuses it and starts nothing. |
| `--cluster` | Work in a cluster: `run --cluster` starts an [interactive session](#interactive-sessions-in-a-cluster) there, or with `--task` or `--task-file` submits a task (a task takes no `PATH` or `--detach`); either needs `--repository` or `--project` and takes no `--login` or agent arguments. `move --cluster` sends the session there; `sessions`, `status`, `attach`, `remote`, `stop`, `resume`, `cancel` and `recover` with `--cluster` read or act on the cluster's sessions only. Implied by `--context` or `--namespace`. |
| `--context NAME` | The cluster, as a kubeconfig context name or a kubeconfig file. Default: the context named `sproozi`. See [Cluster commands](#cluster-commands). |
| `--namespace NS` | Namespace of the cluster executor, such as `sproozi-sessions`, not the `sproozi-system` namespace Sproozi is installed in. Default: the context's namespace, else `default`. |
| `--task TEXT`, `--task-file FILE` | Task for a cluster run to complete, inline or from a UTF-8 file of at most 16 KiB. Choose one. Without either, a cluster run is interactive. |
| `--repository NAME`, `--project ID` | Approved repository and [project](projects-and-revisions.md) for a cluster run; one is required. They set what the session belongs to and its allowances, and the workspace it starts from unless `run` uploads `PATH`. `sessions --project` lists only that project's sessions. |
| `--local` | Move the session to this machine. `move` needs `--local` or `--cluster`. |
| `--model MODEL` | Model the agent added by `init` requests. Without it the agent uses its own default; `run -- --model NAME` chooses per session. |
| `--credential-file FILE`, `--credential-stdin` | Read the provider key from a file only you can read, or from standard input, instead of a hidden prompt. A key is never a command-line value. |
| `--skip-credential-check` | Do not ask the provider to check the key. |
| `--sign-in` | Let the agent sign in to its own provider account instead of storing a key. Refused with `--credential-file`, `--credential-stdin` or `--token`. |
| `--login NAME` | A named login of an agent that signs in itself, so one agent can use several accounts. `init --sign-in --login NAME` sets it up; `run --login NAME` starts a session on it. Default `default`. Lowercase letters, digits and hyphens, at most 24. A session keeps its login when it resumes or moves. |
| `--chatgpt` | Sign the gateway in to your ChatGPT plan in the browser, for an OpenAI agent such as Codex; the gateway keeps the sign-in in `credentials/chatgpt-session.json` and refreshes it. Reuses a valid stored sign-in. |
| `--token` | The stored credential is a sign-in token the gateway attaches, such as one from `claude setup-token`, rather than an API key. Skips the credential check. |
| `--provider-url URL`, `--provider-ca-file FILE` | A private provider endpoint and its PEM CA bundle, for the agent `init` adds. |
| `--instructions-file FILE` | Approved instructions for every session, at most 16 KiB, on the first `init`. |
| `--image REF`, `--build DIR` | Agent image as `REPOSITORY@sha256:DIGEST` or a local `sha256:` ID, or build it from a Sproozi source directory. |
| `--port PORT` | First port to try for the service; default 18443. |
| `--no-service` | Write the configuration without starting the service. |
| `--timeout DURATION` | Limit for `init`; default 30 minutes. |
| `--check-provider` | Make `doctor` ask each provider to check its key (lists models only). |
| `--leave-running` | Stop the service even while sessions run; they keep running until their deadline, or until stopped when they have none. |
| `--anyway` | Make `stop` or `move` begin although the saved session would lack something, such as an unfinished merge or a file that can't be saved. A session in an agent image from before 0.4.0 saves only the open chat and its files; the stop says so when it ends and `--anyway` is not needed. Without the flag, the command names what would be left out and the session runs on. |
| `--yes` | Make `rm` delete without asking. |
| `--json` | Print JSON instead of text. |

Scripts and hand-written administrator setups may also use flags that help
does not show: `--id UUID` and `--operation UUID` (the session and the
operation to repeat), `--config FILE` (a hand-written configuration instead of
an installation, as in [session mobility](../guides/session-mobility.md)),
`--socket PATH` (the service's control socket; with it alone, no
configuration is read), and `--workspace-from`, `--checkpoint-digest` and
`--revision` for a [cluster run from a recorded commit](projects-and-revisions.md).

## Agent arguments

Arguments after `--` on `run` and `resume` go to the agent program for that
execution, after the flags Sproozi sets:

```sh
sproozi run -- --model gpt-5.5 -c model_reasoning_effort=high
sproozi resume 3f2b8c1e -- --model gpt-5.5
```

They stay with the execution: `move --local` keeps them, and a later
`resume` takes its own. When they choose a model (`--model`, or Codex `-m`
and `-c model=...`), the agent uses it. The gateway still decides which
requests and models are allowed and charges them to the session's allowance.

Sproozi refuses, before creating the execution, an argument that would
replace a flag it controls, for example `harness argument "--sandbox" is
refused: Sproozi runs the harness unattended with its own sandbox and approval
mode for codex sessions; remove --sandbox`. The refused flags are:

| Agent | Refused |
| --- | --- |
| `codex` | `--sandbox`, `-s`, `--ask-for-approval`, `-a`, `--dangerously-bypass-approvals-and-sandbox`, `--yolo`, `--approve-for-me`, `--full-auto`, `--cd`, `-C`, `--worktree`, `--oss`, `--local-provider`, `--profile`, `-p`, `--remote`, `--remote-auth-token-env`, `--no-daemon`, `--no-alt-screen`; `-c`/`--config` for `developer_instructions`, `instructions`, `model_instructions_file`, `experimental_instructions_file`, `model_provider`, `model_providers`, `mcp_servers` (every connection, approved or control), `projects`, `sandbox_mode`, `sandbox_workspace_write`, `approval_policy`, `approvals_reviewer`, `check_for_update_on_startup`, `profile`, `profiles`, `notice`, `features.omit_skill_descriptions`, the keys below them and a table that holds one, however TOML quotes, escapes or spaces the key; a `-c` value that is not a TOML key followed by `=` |
| `claude-code` | `--permission-mode`, `--permission-prompts`, `--dangerously-skip-permissions`, `--allow-dangerously-skip-permissions`, `--tools`, `--allowedTools`, `--allowed-tools`, `--mcp-config`, `--strict-mcp-config`, `--plugin-dir`, `--plugin-url`, `--settings`, `--setting-sources`, `--bare`, `--safe-mode`, `--restricted`, `--system-prompt`, `--system-prompt-file`, `--append-system-prompt`, `--append-system-prompt-file`, `--resume`, `-r`, `--continue`, `-c`, `--session-id`, `--fork-session`, `--from-pr`, `--teleport`, `--no-session-persistence`, `--print`, `-p`, `--output-format`, `--input-format`, `--remote-control`, `--cloud`, `--environment`, `--bg`, `--background`, `--desktop`, `--tmux`, `--worktree`, `-w` |
| `copilot` | `--allow-all`, `--yolo`, `--allow-all-tools`, `--allow-all-paths`, `--allow-all-urls`, `--additional-mcp-config`, `--disable-mcp-server`, `--mcp-github-auth`, `--plugin-dir`, `--bash-env`, `--disable-builtin-mcps`, `--enable-all-github-mcp-tools`, `--no-custom-instructions`, `--no-auto-update`, `--no-bash-env`, `--trust-folder`, `--add-github-mcp-tool`, `--add-github-mcp-toolset`, `--resume`, `-r`, `--continue`, `--session-id`, `--connect`, `--prompt`, `-p`, `--output-format`, `--stream`, `--share`, `--acp`, `--remote`, `--remote-export`, `--silent`, `-s`, `--share-gist` |

A long flag is refused with or without `=VALUE`, even one that takes no
value. A single-dash argument with more than one character after the dash,
such as `-cp` or `-mNAME`, is refused whatever it holds, because the agent
reads it as several short options or as an option and its value: write each
short option as a separate argument and give a value as the next argument
(`-c -p`, `-m NAME`), and each is then judged on its own. A value or prompt
of that form, such as `-10`, is refused too. An abbreviated long flag
such as `--cont` is not refused: none of the pinned agent programs expands it
to `--continue`; each rejects it as an unknown option.

A second `--` is refused too, and so is `-c`, `--config`, `--model` or Codex
`-m` given as a separate argument whose value begins with `-` or is missing:
write the value after it, or joined (`--model=NAME`). Other words pass through, so a Codex positional
becomes its first prompt. At most 64 arguments of 4096 bytes each are
accepted, and together they must leave the session's journal room to record
its stop: a session starts with at most about 240 KiB of arguments in all,
and moves once with at most about 128 KiB. `<`, `>`, `&` and control
characters count six bytes each, and `"` and `\` two. A larger total is
refused before anything starts, with `start it with fewer or shorter
harness arguments`. Agent arguments apply on this machine: moving such a session to a
cluster fails with `ID was started with harness arguments, which apply only at
home; it cannot move to NAME`.

## Attaching

`attach`, and `run` and `resume` unless `-d`, put the terminal in raw mode and
pass the agent's terminal output to it. `Ctrl-]` detaches and leaves the
session running.

The agent is untrusted, so the CLI drops the sequences in that output that
write or read this machine's clipboard
([ADR 0085](../adr/0085-attach-drops-clipboard-sequences-and-restores-the-terminal.md)).
Everything else passes unchanged.

| Sequence | Without `--allow-clipboard` | With it |
| --- | --- | --- |
| OSC 52 write (`ESC ] 52 ; Pc ; data`) | Dropped | Passed |
| OSC 52 read (`ESC ] 52 ; Pc ; ?`) | Dropped | Dropped |
| kitty clipboard, OSC 5522, `type=write`, `wdata` or `walias` | Dropped | Passed |
| kitty clipboard, OSC 5522, `type=read` | Dropped | Dropped |
| iTerm2 OSC 1337 `CopyToClipboard`, `EndCopy` and `Copy` | Dropped; text between `CopyToClipboard` and `EndCopy` shows on screen | Passed |
| Every other OSC 1337 command, and every other sequence | Passed | Passed |

A read is never passed: it would send your clipboard to the agent. A dropped
sequence ends where the terminal would end it, or at the first byte that
cannot belong to it, which is shown. While it decides, the CLI holds back at
most 256 bytes of a sequence, and drops a clipboard sequence it cannot decide
within them. Control characters inside a sequence do not hide it.

Outside attach, text from the sandbox, such as a task's result or an exited
agent's last output, is printed with each control character except newline and
tab replaced by `?`. `--json` escapes them instead, so the text it decodes to
is unchanged.

However the attachment ends (`Ctrl-]`, the session ending, a lost
connection, an error or a signal), the CLI returns the terminal to the mode
it found it in. If the session accepted the attachment, the CLI first turns
off what the agent may have turned on: synchronized output, focus reporting,
mouse reporting and its encodings, bracketed paste, application cursor keys
and keypad, the kitty keyboard protocol and `modifyOtherKeys`, a hidden
cursor and text attributes. It leaves the alternate screen only when the
agent's output left the terminal on it. It then starts a new line, clears
below it, and discards terminal input not yet read, such as the terminal's
reply to the agent's last query, so none of it reaches your shell.

## Remote control

`remote`, and `run` and `resume` with `--remote`, switch on a session's
[remote control](../../GLOSSARY.md#remote-control): the agent's vendor then
lets you follow and prompt the session from its phone or web app. The
[guide](../guides/remote-control.md) shows it in use, and
[ADR 0098](../adr/0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)
records the design.

- The command waits up to a minute for the agent to connect, prints how to open
  it, and in a terminal a QR code, and returns. It doesn't open the agent's
  terminal; `sproozi attach` does.
- Claude Code has a link for each session. Codex has a pairing code instead,
  with the time when it expires. Enter or scan it in the ChatGPT app under
  **Codex**, **Settings**, **Pair new device**. A phone that is already paired
  doesn't need it. Sproozi neither stores nor logs the code.
- Codex must be started or resumed with `--remote`. `remote` refuses any other
  Codex session.
- When the agent isn't signed in, the command opens its terminal so that you can
  sign in. Remote control then comes on by itself. Without a terminal on
  standard input, or with `-d`, it says what to run, switches remote control off
  again and exits 1.
- `remote` without `ID` takes the only running session on this machine, or in
  the cluster with `--cluster`. With several it lists each with its agent and
  repository and asks; without a terminal it lists them and exits 1. Sessions
  whose agent has no remote control are left out when another has it.
- `run` and `resume` with `--remote` refuse an agent that has no remote control
  before they start anything.
- `remote` again while it is on prints the link again, or makes a new pairing
  code.
- `remote --off` switches it off, also when the agent doesn't answer or you press
  Ctrl-C. A stop does too. A session that resumes or
  moves starts with it off. A command that still waits for remote control in
  another terminal ends, and doesn't switch it on again.
- `remote --json` prints `id`, `harness`, `state`, and `reason`, `link` or
  `pairing` when there is one. `pairing` has `code`, `scan`, the longer code
  that the QR code holds, and `expires`. Don't keep that output in a log.
  `state` is `on`, `off`, `connecting`, `sign-in`, `failed` or
  `unavailable`. Unless the state is the one you asked for, it exits 1.
  `"remoteOn": true` says that the gateway may still serve remote control after
  the command. With `--off` the state is always `off`; a failure to switch it off
  prints an error instead and exits 1.
- A command that fails, or that you end with Ctrl-C, switches remote control off
  again, unless it was on before. Its error ends with `Remote control is off`,
  `Remote control was on already and stays on` or, when nothing confirms that it
  is off, `Remote control may still be on`. The last two name the command that
  switches it off.
- While it is on, or may still come on, `status` has a line `Remote` with the
  command that switches it off, and `ls` a column `REMOTE`. With `--json` both
  have `"remoteOn": true`.
- When a file of the session [can't be used](#damaged-sessions), `status` says if
  remote control may still be on, `ls` shows `maybe`, and `--json` has
  `"remoteUnknown": true`. `remote ID --off` still switches it off for a session
  that runs on this machine, and so does `cancel`, which otherwise fails. For one
  that may run in a cluster, `--off` says how to find its run.

While it is on, the agent can also reach the account's other remote sessions;
[what the agent can do](../guides/remote-control.md#what-the-agent-can-do) says
how. It can download files from the account, so that your attachments arrive,
unless the [`account` permission](local-installation.md#permissions) is `deny`.

No failure ends the session.

| Error | `reason` | What to do |
| --- | --- | --- |
| `session ID is running, but AGENT isn't signed in there, ...` | None; `state` is `sign-in` | `sproozi attach ID` and sign in, then `sproozi remote ID`. |
| `... hasn't connected remote control yet ...` | None; `state` is `connecting` | Look at the agent's terminal: it may wait for an answer. Then try again. |
| `session ID runs AGENT, which sproozi can't control remotely; ...` | `harness` | Use `sproozi attach ID`. |
| `session ID uses a key or token the gateway holds, ...` | `credential` | Set the agent up with `sproozi init --sign-in`, or ask the cluster's administrator, then start a new session. |
| `this cluster doesn't offer remote control; ...` | `not-offered` | Ask the administrator to [offer it](cluster-executors.md#remote-control). |
| `session ID runs in an earlier release's agent image, ...` | `image` | [Change the agent image](local-installation.md#change-the-agent-image), or ask the cluster's administrator to, then start a new session. |
| `session ID started without remote control; ...` | `launch` | `stop` the session, then `resume ID --remote`. A Codex session needs `--remote` when it starts or resumes. Another started before this release, or before the cluster offered it. |
| `... its terminal wasn't at AGENT's prompt, ...` | `terminal` | `sproozi attach ID`, close the open dialog, then try again. |
| `... AGENT couldn't connect remote control. ...` | `refused` | Check that your account includes it and your organisation allows it. The agent's terminal may say more. |
| `... the request that AGENT made for it wasn't accepted. ...` | `request` | The agent or its vendor's service may have changed. Update sproozi, then `stop` and `resume` the session. |
| `... AGENT was waiting to try again after attempts that were refused; ...` | `waiting` | Try again. The agent asked for remote control while it was off. |
| `the running Sproozi service is older than this command and has no remote control, so it is off; ...` | None | Run `sproozi service stop` and `sproozi service start`, then try again. |
| `remote control of session ID was switched off while this command waited for it, ...` | `switched-off`; `state` is `off` | Someone ran `sproozi remote ID --off`. Run `sproozi remote ID` to switch it on again. |
| `... didn't connect remote control in time; ...` | `timeout` | Try again. |

## Stopping, removing and recovering

`stop` and `move` wait for the agent's current turn. After 30 seconds they
print `Waiting for the agent in session ID to finish its current turn or
command; run "sproozi cancel ID" in another terminal to stop it now instead,
which discards the session.` After about two minutes without a finished turn they fail with, for example, `the stop is
still waiting for the current Claude Code turn to finish; the session keeps
running with its terminal input paused: run "sproozi stop ID" to keep waiting,
or "sproozi cancel ID" to force-stop and discard it` (a stuck `move` names `sproozi
recover ID` instead). The session stays `stopping`, on this machine and on a
cluster executor alike. `sproozi status ID` and `sproozi ls` then say what the last
attempt waited for and which command finishes the stop. While a first attempt
runs, and after the service restarts, they only name the command that continues
the stop. Running `stop` again, with
any operation, continues the same stop, and `recover`, `attach` and `resume`
name `sproozi stop ID` too, so there is one way on. A session with no
conversation yet stops within a few seconds and keeps its files; `resume` then
starts a new conversation with them. A resumed session stopped
without a new prompt stops at once and keeps its conversation.

A checkpoint holds the workspace and every chat, within two limits. What it holds
is at most the session's volume: `local.volumeBytes`, 512 MiB by default, on this
machine, and the AgentRuntime's workspace `sizeLimit` on a cluster. Its file, packed,
is at most `maxCheckpointBytes`: `local.maxCheckpointBytes`, 64 MiB at most, on this
machine, and the executor's own on a cluster: 256 MiB at most, or 64 MiB at most for an executor that also runs remote work. Conversation text
packs to a fraction of its size; images, PDFs and Git's history hardly pack at all.
When a session holds more than either limit allows, the stop saves the rest and lists
what it left out, with the limit that left it out: Git's history first, when that lets
a chat in, then the chats least recently used, then the largest working files, and the
open chat only when it can't fit at all. A resume on this machine refuses a session that
holds more than `local.volumeBytes` before it makes anything: `session ID can't start on
this machine: it needs N MiB of room once restored, more than the M MiB that
local.volumeBytes gives a session; ...`, with how to raise the setting. Its work is
kept, and `sproozi resume ID` continues it once the setting is raised. This
machine's other refusals of a resume, such as a saved file larger than
`local.maxCheckpointBytes`, read the same way.

A stop waits for the agent only while its turn is under way or its files are still
changing, and says what for:

| The stop waits for | What to do |
| --- | --- |
| `a Codex tool call to record its result` | A tool of the last turn may still run. Keep waiting. If nothing runs any more, `sproozi cancel ID` ends the stop and discards the session. |
| `Codex to start its first turn` or `the current Codex turn to complete` | The turn is still under way. Wait, or press Esc in the terminal first to interrupt it. |
| `a Codex subagent to finish its turn` or `another Codex conversation to finish its turn`, with the other conversation's title when it has one | Wait: the stop keeps the conversation you used last once the others have ended their turns. |
| `Codex's session journal to settle` | Codex wrote to its files a moment ago, or a prompt was typed just before the stop. The stop goes on by itself once the files are still. |
| `Codex, whose conversation files are damaged`, `Codex, whose conversation is larger than a stop can save` or `Codex, whose home holds more threads than a stop can check` | Run `sproozi stop ID` again: these often show only while the files settle, and the stop then finishes. If it still waits after a minute, Sproozi can't tell which conversation to keep. Copy what you need from the terminal, then `sproozi cancel ID`, which discards the session. |

A conversation that no limit saves, or whose files are damaged, doesn't hold the
stop. The session stops and keeps its files, with the conversation as it was when
it last started, and `stop` and `status` say `Lost`. Commands such as `/new` can't help once a stop has begun,
because the terminal's input is paused. Before you stop, `/new` and a prompt start
a conversation that a stop can save; the large one is then left behind.

A turn that ended without completing does not hold a stop: one that failed on a
provider error, a rejected key or a spent allowance, one you interrupted with
Esc, or a Codex `!` shell command. `stop` keeps the workspace and the whole
conversation, and `resume` continues it, with a new allowance. Copilot takes a
prompt you interrupted before any reply back out of the conversation. While
the agent is still retrying a failed model call its turn is running, so `stop`
waits: Claude Code repeats a refused call up to ten times, which takes about
three minutes, and Copilot up to five, about one. Press Esc first to stop
sooner. A first visit of Claude Code or Copilot whose only turns failed, or for
Copilot were interrupted, has no conversation to keep; its files are kept.

`cancel` ends a stop that still waits, and it discards the session.

Commands you type inside the agent, such as `/model`, `/compact` or a finished
`!` shell command, don't hold a stop. One still running does, and so does a
subagent of Codex or Claude Code still working. A process the agent left running in the background
after its turn doesn't: it ends with the container.

Every conversation of the session is kept, also after `/new`, `/clear`, `/fork`,
`/branch`, `/resume`, or when a vendor's app began it. `resume` opens the one you
prompted last, and the others are in the agent's own list (`/resume`). A turn or
command still running in another conversation holds the stop too, and the message
names that conversation. After you go back in Codex with Esc, `resume` opens the
conversation as you left it. A conversation that couldn't be saved is named with
the reason.

`stop` and `move` refuse to begin while Claude Code shows a dialog, such as the
one `/model` or `/status` opens, or Copilot waits for your answer to a question.
Only you can end those, and a stop pauses your input. The session runs on as it
was, and the message says what is open. Attach, close the dialog or answer the
question, and try again. If you can't, `sproozi cancel ID` ends the session and
discards its work; it and the session's deadline don't ask. A Copilot question
you left open in another conversation with `/new` isn't refused, and still holds
a stop. A dialog Claude Code opens after the stop began still holds it: then
keep waiting, or cancel, which discards the session. Codex's and Copilot's menus
don't hold a stop, and a draft you left unsent in any of them isn't sent or
kept.

On this machine, `stop` and `move` also refuse to begin when one of the
session's containers isn't the one Sproozi made, as when the service's settings
or release changed while the session ran. Nothing is stopped or changed: the
session runs on with its last save, and the message names the container. Put the
settings or release back, restart the service, and stop again. The deadline's
stop is refused the same way, since nothing could stop the session safely. One
found only after the stop began leaves the session stopping, and stopping again
goes on once it is put right; neither ends as `unknown-stop`.

A stop keeps the workspace except the entries its checkpoint cannot hold,
which it leaves out rather than failing: a symbolic link the agent made, a
repository it cloned inside the workspace, and the others listed under [what
a stopped visit keeps](native-control.md#what-a-stopped-visit-keeps). `stop`
then lists them, and so do `status` and `resume` until a later stop replaces
the checkpoint:

```text
Stopped session ID; its work is kept.
Left out   2 workspace entries its checkpoint cannot hold, which resume does not restore
           "link": a symbolic link
           "vendor-src": a nested Git repository
Continue it with: sproozi resume ID
```

Each path is quoted, with control characters escaped. At most 20 are listed,
then `and N more`. A left-out tracked file shows as deleted after `resume`;
recreate what the agent needs, such as cloning the repository again. With
`--json` the list is `omitted`: `count`, and `listed` with each `path` and
`reason`. A cluster executor's own sessions do not list it in the cluster's
`stop` or `status` output yet; `pull` the session and `status` shows it.

If the agent exits by itself, for example after `/exit`, `/quit` or Ctrl-D or on
an argument it rejects, the service notices within about five seconds, stops the
session through the same path and saves its files and conversation as they were,
with every managed harness; `resume` continues both. A nonzero exit code leaves it `failed`;
`status` prints `Exited     code N` and the last lines the agent printed, and
`attach` refuses with `session ID stopped because its agent exited with code
N; see "sproozi status ID", then "sproozi resume ID" to continue it or
"sproozi rm ID" to remove it`. Code 0 leaves it `retained`. `stop` and `status` add
one of the lines in the table below when something was cut short or
lost, and the service logs `Discarded the captured state of stopped visit …`
when it could not save the conversation. A capture
that fails for any other reason fails the stop; `sproozi stop ID` tries
again, and `sproozi cancel ID` ends a stop that cannot finish
([what a stopped visit keeps](native-control.md#what-a-stopped-visit-keeps)).
A stop that fails leaves the session `stopping` or `unknown-stop`. The
service on this machine does not repeat it by itself, unlike a cluster
executor, which retries its own: run `sproozi stop ID` or `sproozi recover
ID` to try again, or `sproozi cancel ID`. Once the session's deadline passes,
both repeat it while its work can still be saved, and once more after that.
This holds on this machine and for a session moved to a cluster: the service
asks the cluster executor, and an executor older than this Sproozi reports no
exits, so its sessions stay `active` until `stop`.

A session with a deadline (`--max-duration`, or `maxDuration` in
`config.json`; none by default) is stopped the same way when it reaches it, and
the session is `retained`, not `failed`: `status` prints `Stopped    at its deadline`, and
its JSON `exit` has `"deadline": true`. The deadline is wall-clock time. If the
computer slept past it, the service stops the agent within about five seconds
of waking.

The agent's files and conversation are saved as they were at the deadline, with
every managed harness, on this machine and on a cluster, and `resume` continues
both ([ADR 0101](../adr/0101-a-deadline-saves-the-work-as-it-was.md)). As with any stop, what
doesn't fit the [two limits](#stopping-removing-and-recovering) is left out and
named, and the rest is saved.

A session whose last turn is unfinished can't be moved or pulled to v0.3.2 or
earlier: upgrade that Sproozi first.

However the agent ended, `status` adds a line when something was cut short or
lost:

| Line | Meaning | In JSON |
| --- | --- | --- |
| `Unfinished its last turn` | The agent ended in the middle of a turn, at the deadline or because it was quit. The conversation is saved up to there, without any reply text the agent had not yet written down. | `checkpointInfo.interrupted` |
| `Lost       its conversation since the last save` | The conversation could not be read, or is too large to save. The files are saved, with the conversation as last saved. | `exit.lost` is `conversation` |
| `Lost       its work since the last save` | Nothing could be saved, as with a sandbox image from an earlier Sproozi. | `exit.lost` is `all` |

The agent ends at the deadline, and the service on this machine, or the cluster
executor, then has 5 minutes to save the work. Time this computer sleeps doesn't
count, so a laptop that slept past the deadline saves the work when it wakes. If
it can't, the session is
`failed`, its message says the work since the last save is lost, and `resume`
continues from that save. That happens when the service or the executor was down
for all of that time, or when the sandbox Pod was evicted or deleted first
([ADR 0100](../adr/0100-an-expired-cluster-session-is-saved-before-its-sandbox-goes.md)).

A deadline can also pass before the session starts at its destination: a
`run` or `resume` interrupted before its agent started and retried later, or
a `move` that begins after the deadline, such as `sproozi move ID --local` of
a session on a cluster. Nothing starts after the deadline, but the session is
not left waiting
([ADR 0060](../adr/0060-no-state-waits-on-a-deadline-to-end.md)):

- `resume` ends that start or move, then continues the session with a new
  deadline.
- `recover`, `move`, and a retried `run` or `resume` with the same operation,
  end it and reply with `session ID reached its deadline before it started, so it is stopped with its work kept; continue it on this machine with "sproozi resume ID", which gives it a new deadline`.
- `stop` ends it and reports the session stopped, as for any other stop.

The session is then `retained` with what it had kept. That is the checkpoint
the move's stop saved, the checkpoint from before an interrupted resume, or,
for a run that never started, the workspace it captured, which `resume` starts
a new conversation from. If the destination had in fact started without the
service recording it, it is stopped forcibly, so whatever the agent did there
by itself is not kept; no input can be lost, because nothing could attach to
it.

Before it ends the start, the service makes sure no agent runs, or can start,
at the destination. Until Docker or the cluster can show that, nothing is
recorded: the session stays `preparing` or `activating`, and the command
replies `session ID reached its deadline before it started, but the placement
has not shown that nothing runs at the destination: WHAT; repeat the command
once Docker or the cluster is reachable to end the start with the work kept,
or run "sproozi cancel ID", which records the cancellation now and finishes it once the placement can show that nothing runs there`. `WHAT` names what is missing,
such as `it cannot be inspected` or `its preparation remains unknown`, with
the placement's own error. On a cluster the executor shows it by aborting the
preparation, as for a [cancelled session whose sandbox has not started
yet](#status-and-listing-output): a run waiting under a concurrency cap, one
admitted with no Pod, and one the executor recorded but never registered all
end this way once the controller has ended the cancelled run and any Pod it
created is seen to stop, and repeating the command finishes an attempt that
could not show that yet. Two cluster cases cannot be shown to hold no agent,
however often the command is repeated: an executor older than this release,
which cannot abort a preparation that has not reported its Pod, and a visit
whose registration an administrator deleted or whose run one replaced. In
those, `cancel` records the cancellation but replies that the placement has
not yet proved the agent stopped, and `recover ID` finishes it only once the
placement can show that: for an older executor, once it is updated.

Until one of these commands runs, `status` prints `Overdue    its deadline
passed before it started` and `Continue it with: sproozi resume ID, which
ends this start with the work kept; if the placement cannot show that nothing
runs there, sproozi cancel ID records the cancellation and finishes it once the placement can`.

An agent whose container was stopped from outside, or which Sproozi stopped
forcibly after a graceful stop failed, is also `retained`, whatever its code:
`status` prints `Stopped    its container was stopped before the agent
finished` or `Stopped    forcibly, after a graceful stop failed`. The JSON
`exit` names why the agent ended in `cause`: `exited`, `deadline`,
`terminated` or `failed` (see [native launch and
control](native-control.md#exit-reports)).

A stopped session's phase is `retained`, or `failed` after its agent exited
with an error. `resume` continues either; `attach`, `move`, `cancel` and
`recover` refuse it with `session ID is retained (stopped, with its work
kept); "sproozi resume ID" continues it`, or the `failed` message above. A
pull whose claim is not recorded yet is `importing`; every command but `pull`,
`status` and `rm` refuses it with `session ID is still being pulled; finish
with "sproozi pull ID" first`. A stop whose record of the session could not be
saved after its agent stopped, for example because the service's catalogue
was full, still reads as `retained` or `failed` with that stop's checkpoint,
and the next `resume`, `stop` or `rm` records it. Every other phase is the
current execution's: `preparing`, `activating`, `active`, `stopping`,
`unknown-stop`, `unknown-usage`, `cancelling` or `cancelled`; a session never
reports `idle`. A session whose own files can't be used is
[`damaged`, `needs-update` or `unusable`](#damaged-sessions).

A command the session's phase does not allow is refused with one reply per
state, which names the commands that work from it. A command that names the
session's current execution instead of the session gets the same reply:

| State | Refused | Reply |
| --- | --- | --- |
| `importing` | `resume`, `attach`, `stop`, `move`, `recover`, `cancel` | `session ID is still being pulled; finish with "sproozi pull ID" first` |
| `retained` | `attach`, `move`, `recover`, `cancel` | `session ID is retained (stopped, with its work kept); "sproozi resume ID" continues it` |
| `failed` | `attach`, `move`, `recover`, `cancel` | `session ID stopped because its agent exited with code N; see "sproozi status ID", then "sproozi resume ID" to continue it or "sproozi rm ID" to remove it` |
| `preparing` or `activating` | `resume`, `attach`, `rm` | `session ID is still starting or moving; run "sproozi recover ID" to finish that first, or "sproozi cancel ID" to stop and discard it now` |
| `preparing` or `activating` after its deadline | `attach`, `rm` | `session ID reached its deadline before it started; "sproozi resume ID" ends that start and continues the session with a new deadline, or, if the placement cannot show that nothing runs there, "sproozi cancel ID" records the cancellation and finishes it once the placement can show that` |
| `active` | `resume`, `rm` | `session ID is running; attach to it with "sproozi attach ID", stop it with "sproozi stop ID", or force-stop and discard it with "sproozi cancel ID"` |
| `stopping`, `unknown-stop` or `unknown-usage`, of a stop | `resume`, `attach`, `rm` | `session ID is still stopping; run "sproozi stop ID" to finish, or "sproozi cancel ID" to force-stop and discard it` |
| the same, of a move | `resume`, `attach`, `rm` | `session ID is still stopping to move; run "sproozi recover ID" to finish the move, or "sproozi cancel ID" to force-stop and discard it` |
| `cancelling`, or `unknown-stop` or `unknown-usage` of a cancellation | `resume`, `attach`, `rm` | `session ID is being cancelled; run "sproozi recover ID" to finish the cancellation, then "sproozi rm ID" to remove it` |
| `cancelled` | `resume`, `attach`, `stop` | `session ID was cancelled, so it cannot be stopped or resumed; remove it with "sproozi rm ID", and start new work with "sproozi run"` |

The service carries out every command a state does not refuse. It handles
some itself: `pull`, `stop` of a stopped session, which reports it stopped
again, `resume` of one, which starts a new execution, and `rm`. The rest go
to the session's execution, which may still refuse them with one of the
replies listed after `rm`. `attach` refuses before it prints `Attached`.
Each `resume` is a new execution, so the `executionId` changes while `id`
and `threadId` stay the same.

An interrupted `resume` can keep a new execution that the session never
recorded. Nothing ran in it. It counts towards the service's 256 executions
until the session's next `resume` or `rm`, which cancels and deletes it
([ADR 0063](../adr/0063-a-session-releases-executions-it-never-recorded.md)).
If that cancellation cannot finish, `resume` goes on and the service logs
`Failed to release an execution session ID never recorded: …`, while `rm`
refuses with `cancelling execution EXECUTION that session ID never recorded:
…`; either tries again next time, so repeat it once Docker or the cluster is
reachable. A journal the service cannot read, such as one a newer release
wrote, is kept, and the service logs `Failed to read execution EXECUTION's
journal FILE, so kept it: …` once. Since the service cannot tell which
session such a journal belongs to, `rm` of its session goes ahead and leaves
it, still counting towards the 256, and `ls` shows it as a
[damaged session](#damaged-sessions) of its own.

`rm ID` deletes a `retained`, `failed`, `cancelled` or `damaged` session: its record, its executions'
journals, and the saved workspaces, checkpoints and profiles no other session
uses. It keeps the accounting and grant records, and the service's record of
each finished container.

In a terminal, `rm` of a `retained` or `failed` session whose stop kept a
checkpoint, here or with `--cluster`, first prints `The commits and files of
session ID may exist nowhere else, and deleting them cannot be undone.`, links
[the way to copy them out](../guides/local-sessions.md#copy-a-sessions-work-into-your-repository)
and asks `Delete session ID? [y/N]`. Any answer but `y` or `yes` deletes
nothing, prints `error: session ID was not deleted` and exits 1. Sproozi can't
tell whether you copied the work, so it asks either way. `--yes`, `--json`, or
standard input or standard error that is not a terminal skips the question.

Besides the replies in the table above, `rm` refuses:

| Reply | Cause | Run |
| --- | --- | --- |
| `another operation is in progress; run the command again shortly` | Another command on this session held it for more than five seconds. Operations on other sessions never delay `rm`. | `rm` again. |
| `session ID is still being pulled, and its cluster did not say whether it hands the session over (...); finish with "sproozi pull ID" first` | `rm` of an `importing` session whose cluster could not be reached. | `sproozi pull ID`. |
| `session ID was not removed: its cluster handed it to this machine, which finished pulling it, so it is now retained here; run "sproozi rm ID" again to remove it, or "sproozi resume ID" to continue it` | `rm` of an `importing` session whose cluster then handed it over. | `rm` again, or `resume`. |

`rm` of an `importing` session first asks the cluster again to hand it over,
with the pull's own request, which the cluster answers as before if it
already did. It deletes the copy and its checkpoint only when the cluster
refuses, as when another machine pulled the session first.
| `session ID has execution EXECUTION, which the session never recorded and which may hold work; it is kept until you remove it: see "sproozi status EXECUTION", run "sproozi cancel EXECUTION" if it still runs, then "sproozi rm EXECUTION", then remove the session` | The session has an execution it never recorded that ran. No command of this release leaves one. | The commands it names, then `rm ID`. `rm EXECUTION` of an unrecorded execution that has not settled replies the same. |

When an earlier operation blocks a command, the service refuses it and names
the command that unblocks it. Nothing was recorded, so there is no retry
hint. `ID` is the session and `OP` an operation.

| Reply | Cause | Run |
| --- | --- | --- |
| `session: previous KIND requires recovery; run "sproozi recover ID" to finish it, or "sproozi cancel ID" to stop and discard it now` | A `move` or `stop` while an earlier `start`, `resume` or `move` is unfinished, before its deadline. After the deadline, `stop` and `move` end it instead. | `sproozi recover ID`, or `sproozi cancel ID`. |
| `session ID reached its deadline before it started, so it is stopped with its work kept; continue it on this machine with "sproozi resume ID", which gives it a new deadline` | `recover`, `move`, or a retried `run` or `resume`, of a session whose start or move its deadline passed. The command ended it, and the session is `retained`. | `sproozi resume ID`. |
| `session ID can never start at its destination: its allowance is spent, so it is stopped with its work kept; continue it on this machine with "sproozi resume ID"` | A `move` whose stop used up the session's allowance of any capability. The move stopped the agent and kept its work, and the session is `retained`. | `sproozi resume ID`, which gives it a fresh allowance. |
| `session: the execution's journal has no room for another visit; run "sproozi stop" and then "sproozi resume" for the session, which continues it in a new execution with its own journal` | A `move` of a session moved so many times that its execution's journal, at most 1 MiB, could not also keep the move and the stop or cancellation that may follow it: about 400 moves with one allowance, fewer with more allowances or with harness arguments. Nothing was recorded, and the session keeps running. | `sproozi stop ID`, then `sproozi resume ID`. |
| `session: the execution's journal has no room for another visit; start it with fewer or shorter harness arguments` | A `run` or `resume` whose harness arguments are so large that the execution's journal could not keep its first visit and that visit's stop. Nothing was recorded. | The command again with fewer or shorter agent arguments. |
| `session: journal exceeds bound` | A command on a session an earlier release moved to its journal's bound, whose stop, or the move that crossed the bound, could not be written. `stop` and `move` after such a move reply that the previous move requires recovery. | If `sproozi status ID` shows it `preparing`, `sproozi cancel ID` ends it, then `sproozi rm ID` removes it; it cannot be resumed. In another state no command of this release ends it. |
| `session ID reached its deadline before it started, but the placement has not shown that nothing runs at the destination: WHAT; repeat the command once Docker or the cluster is reachable to end the start with the work kept, or run "sproozi cancel ID", which records the cancellation now and finishes it once the placement can show that nothing runs there` | `resume`, `recover`, `stop` or `move` of such a session while Docker or the cluster cannot show that no agent runs there. Nothing was recorded. | The same command once it is reachable, or `sproozi cancel ID`, then `sproozi recover ID` until it finishes. |
| `session ID is still stopping; run "sproozi stop ID" to keep waiting, or "sproozi cancel ID" to force-stop and discard it` | A `move` while a stop is unfinished. | `sproozi stop ID`, or `sproozi cancel ID`. |
| `session: cancellation unfinished; run "sproozi recover ID" to finish the cancellation` | A `move` or `stop` while a cancellation hasn't yet proved the agent stopped and its usage settled. | `sproozi recover ID`. |
| `session: the writer stopped, but its usage is not finalized yet; recover again once the placement can finalize it` | `recover` of a cancellation whose usage could not be settled yet. | `sproozi recover ID` again; the service log has the cause. |
| `session: the placement has not yet proved the writer stopped; recover again once it is reachable` | `recover` of a cancellation that could not confirm the agent stopped. | Restore Docker or the cluster, then `sproozi recover ID`. |
| `session ID was cancelled, so it cannot be stopped or resumed; remove it with "sproozi rm ID", and start new work with "sproozi run"` | `stop`, `resume`, `move` or `attach` of a cancelled session. Nothing can continue it. | `sproozi rm ID`. |
| `session ID now records execution EXECUTION; run the cancellation again` | `cancel EXECUTION` of an execution its session had not recorded, while a `resume` recorded it. Nothing was cancelled. | `sproozi cancel EXECUTION` again, or `sproozi cancel ID`. |

When a Docker command the service runs fails, the error includes Docker's
standard error, cut to its first 4096 bytes and marked ` [output truncated]`.

### Damaged sessions

A session can't go on without its entry in `state/sessions`, the journal of its running
execution, and the checkpoint or workspace of its last stop. When one of these files
can't be used, `ls` and `status` show the session's full ID, what is wrong and what to
do; with `--json` these are `problem` and `next`. Other sessions work as before. Until
the file can be used or the session is removed, the service
[deletes no checkpoint](local-installation.md#held-clean-up).

| Phase | What is wrong | `next` | `rm` |
| --- | --- | --- | --- |
| `damaged` | The content is lost: the file is missing, empty, cut short or not valid, of an earlier version, or doesn't match its digest. | `sproozi rm ID` | Removes it. |
| `needs-update` | The file is whole, but this release can't use it, so a newer one probably wrote it. | `update Sproozi` | Refuses. |
| `unusable` | The file can't be used now, but may be whole: other users can read it, you can't, it is a link, or any other error. | The command or step that corrects it, such as `chmod 600 FILE`. Absent if Sproozi doesn't know one. | Refuses. |

Every command that needs the file is refused with the same problem and advice, and does
nothing. If the newest release can't use a `needs-update` file either, restore the file
from a backup.

`rm ID` of a `damaged` session doesn't read what it kept. It stops and removes what the
session still runs on this machine, whatever its phase was, and then deletes its
entry, journals and checkpoints. In a terminal it first says that the commits, files
and conversation it kept are lost, and asks. It looks at the file again before it deletes
anything. If the file was put right or changed while `rm` waited for your answer, it
refuses and the session stays as it is. If that happened while `rm` stopped what the
session ran, `rm` deletes nothing either, but a session that was running has been stopped
by then and can't be continued: its files stay, and `stop` and `resume` don't bring it back.

If the journal of what it ran is lost, Sproozi can't tell whether you had moved the
session to a cluster, and `rm` says so (`clusterUnknown` with `--json`). There it keeps
running until its deadline, or with none until it is stopped. `sproozi ls --cluster`
lists only sessions that the cluster owns, not one moved to it. To look, run
`kubectl get agentruns -A`: a moved session is a run whose name starts with `session-`.

If the execution that kept a checkpoint still has a whole copy, the service repairs the
lost one from it, and the session isn't damaged.

`sproozi service stop` doesn't wait for a session in one of these phases. It names those
whose containers still run.

## Workspace problems

`run` copies the repository at `PATH` into the session. It refuses, with no
retry hint:

| Reply | Run |
| --- | --- |
| `workspace: PATH does not exist; run it on the top-level directory of a Git repository` | `sproozi run` in, or on, a Git repository. |
| `workspace: ordinary Git directory required; PATH is inside the repository at TOP; try: sproozi run TOP` | Run it on the repository's top level, as it says. Elsewhere it says `PATH must be the top-level directory of a Git repository, holding its .git directory (linked worktrees and submodules are unsupported)`. |
| `workspace: ignored file NAME does not exist in the repository`, or `NAME is not ignored by Git, so it is copied already; leave it out of --include-ignored` | Correct or drop that `--include-ignored`. |
| `workspace: the repository has no commits; make a first commit in PATH, then run again` | `git commit`, then `sproozi run`. |
| `workspace: "NAME" is unsupported: REASON`, such as `a symbolic link` or `a nested Git repository` | Remove or move `NAME`, or list it in `.gitignore` so the session does not copy it, then `sproozi run`. A stop leaves such an entry out instead. |
| `workspace: byte limit exceeded: expanded Git objects total N MiB, and M MiB remains after working files; local.maxCheckpointBytes is L MiB: raise it ...` | Raise `local.maxCheckpointBytes` in `config.json` (at most 64 MiB, with `local.retainedBytes` at least twice it), then `sproozi service stop` and `sproozi service start`. |
| `the sessions kept on this machine would take N MiB, but local.retainedBytes is M MiB; ...` | Remove sessions you no longer need with `sproozi rm`, or raise `local.retainedBytes` in `config.json`, then run `sproozi service stop --leave-running` and `sproozi service start`. Running sessions still stop and are kept. |

## Cluster commands

`pull`, and `run`, `move`, `sessions`, `status`, `cancel` and `recover` with
`--cluster`, reach a [cluster executor](../../GLOSSARY.md#cluster-executor) in a Kubernetes cluster.
`--context` names a kubeconfig context, or a kubeconfig file whose current
context is used; without it, the context named `sproozi`. A context name wins
over a file of the same name. `--namespace` overrides the context's namespace.
`--context` or `--namespace` alone implies `--cluster`.
[Cluster executor access](cluster-executors.md) shows how to create the
`sproozi` context and lists every error with its fix.

`move --cluster` and `pull` hand the selection to the service, which reaches the
cluster itself and remembers the executor, so it keeps working after the
command exits. `move ID --local` needs no context. A `pull` the service already
began continues from the same executor when you repeat it.

A session goes to one machine. Several machines can use the same cluster
credential, and a pull belongs to the machine that runs it: once one has
pulled the session, the cluster refuses every other, and a pull still
unfinished on one machine is replaced by a `pull` on another. Repeating
`pull` on the same machine is always the same pull. The refusal depends on
what this machine holds:

| Reply | Cause | Run |
| --- | --- | --- |
| `the cluster did not hand session ID over to this machine (...), as when another machine pulled it first or it has not stopped, and nothing was copied here; "sproozi status ID --cluster", with the --context or --namespace of this pull, shows its phase: a pulled session continues on the machine that pulled it` | This machine holds nothing of the session, and the cluster refused it: another machine pulled it, it still runs, or the cluster no longer holds it. | `sproozi status ID --cluster`. If it shows `pulled`, `sproozi resume ID` on the machine that pulled it; if it still runs, `sproozi stop ID --cluster`, then `pull` again. |
| `the cluster did not hand session ID over to this machine (...), as when another machine pulled it first, so this machine's copy cannot run; "sproozi rm ID" removes it` | This machine began the pull, and another replaced it or pulled the session before it finished. | `sproozi rm ID`. The copy stays `importing` until then, since it may be the only one of the session's work. |

Any other failure, such as a lost connection, keeps an `importing` copy too,
and repeating `pull` finishes it.

The service tells its pulls from other machines' by a random ID it keeps in
`service-id.json` in its directory. A copy of that directory on a second
machine, such as a clone or a restored backup, has the same ID, so the cluster
takes both for one machine: use one of them only.

Releases up to v0.3.1 gave every machine's pull the same identity, so a second
machine could pull and resume a session the first already had. Upgrade every
machine that uses the cluster, and restart its service:

| Situation | What happens |
| --- | --- |
| A pull the earlier release left `importing` | `pull` finishes it as the earlier release would have, and `rm` asks the cluster with the same request. |
| A session a machine pulled with the earlier release | It stays with that machine. Every machine on this release is refused it, including its own once its copy is removed. A second machine still on the earlier release is not refused: the cluster cannot tell the two apart. |
| Two machines on the earlier release both left the same session `importing`, or both hold it | The cluster cannot tell them apart after the upgrade either. Keep one, and run `sproozi rm ID` on the other; where it is still `importing`, the cluster may first finish that pull, and a second `rm` then removes it. |
| This release's CLI, an earlier service still running | `pull` replies `the running Sproozi service is older than this command, so nothing was pulled; ...`. Restart the service as it says. |
| An earlier CLI, this release's service | The service uses its own identity, so a second machine is refused. |
| An earlier executor | It refuses a second machine as this release's does. One older than v0.3.0 also refuses a `pull` from another machine while a pull is unfinished, and one older than this release does so for a session that a release before v0.3.0 stopped; update the executor. |

If the service no longer knows the executor a pull began with, for example
after `executors.json` was moved aside, `pull` of the `importing` session
replies `no cluster executor named "NAME" is known to this service; reach it
with --context`, and `rm` refuses it as still being pulled. `pull ID
--context CONTEXT` records the executor
again only if it reports the name `NAME` and still holds this pull, and then
continues the pull. Otherwise it changes nothing and replies `this context
reaches the cluster executor "OTHER", but the pull of session ID began with
"NAME"; ...` or `the cluster executor "NAME" this context reaches does not
hold the pull of session ID: it may be a different cluster's executor of the
same name, or the cluster no longer holds the session; nothing was changed`.
In the last case, if the cluster the pull began with no longer holds the
session, no command removes the `importing` copy: it stays until you
[discard every local session](local-installation.md#refused-placement-records)
by deleting `state/`.

On a machine with the `sproozi` context and no installation, a command about
existing sessions given without `--cluster` fails with `no Sproozi installation
at DIR; add --cluster for the sessions of the cluster your "sproozi" context
reaches, ...`. Cluster commands need no installation.

`sessions` without `--cluster` lists this machine and, when the `sproozi`
context exists, its cluster; an unreachable cluster is reported by its context
on standard error. With `--cluster`, `status` prints the session's phase, problem and its untrusted final text;
`--json` prints the cluster's status document.

`attach`, `stop`, `resume`, `status`, `cancel` and `recover` need `--cluster`,
`--context` or `--namespace` for a session the cluster owns: without one they
look only on this machine, even when the ID appears in `sproozi ls`, and
answer `no session ID starts with ID on this machine; "sproozi ls" lists
sessions, and a session in a cluster needs --cluster or --context`. The
cluster's catalogue does not record which context reaches it, so the CLI
never guesses one.

### Interactive sessions in a cluster

`run --cluster` without `--task` or `--task-file` starts an interactive session
that the cluster's [cluster executor](cluster-executors.md#interactive-sessions)
owns, and connects the terminal to it once it runs, as `run` does on this
machine. It needs `--repository NAME` or `--project ID`, which set what the
session belongs to and its allowances. The workspace comes from one of two
places:

| Command | Workspace |
| --- | --- |
| `sproozi run --cluster --repository NAME` | The approved repository's snapshot, as for a task. A repository approved only by URL starts empty; ask the agent to fetch it. |
| `sproozi run --cluster --repository NAME PATH` | A copy of the Git repository at `PATH`, made as a local `run` makes it and uploaded with the submission. Ignored files stay behind unless `--include-ignored` names them, and the [workspace problems](#workspace-problems) refuse it the same way before anything is sent. The upload is at most the executor's `maxCheckpointBytes`. |

Each executor runs one harness, and Codex and Claude Code executors each run
tasks and interactive sessions. `--harness`
defaults to the first agent set up on this machine, else `codex`, and must
name the executor's harness; reach the executor for another harness with
`--namespace`, for example `sproozi run --cluster --namespace
sproozi-claude-sessions --harness claude-code --repository NAME`.

`PATH` is the same operand as a local `run`, but has no default: without it a
cluster session starts from the approved repository, never from the current
directory. `--max-duration DURATION|none` applies as for a task, `-d` starts
without attaching, and `--workspace-from` (instead of `PATH`) starts from a
[recorded commit](projects-and-revisions.md).

While the session starts, `run` and `attach` print `Waiting for session ID to
start in cluster NAME; Ctrl-C stops waiting and leaves it starting`, then
attach. `Ctrl-]` detaches and leaves the session running; the CLI prints
`Left session ID. Back to it: sproozi attach ID --cluster   Stop it: sproozi
stop ID --cluster   List: sproozi ls --cluster`. When the terminal closes by
itself, as it does when you quit the agent, the line names `sproozi resume`
instead. The suggested commands repeat
`--context` and `--namespace` when you gave them. The terminal behaves as on
this machine: raw mode, resizing and output replay after reconnecting, within
the executor's per-attachment bounds of 8 MiB of input and 64 MiB of output.

`stop ID --cluster` waits for the agent's current turn. After 30 seconds, or
when the executor answers that it still waits, the CLI prints `Waiting for the
agent in session ID to finish its current turn or command; run "sproozi cancel
ID --cluster" in another terminal to stop it now instead, which discards the
session.` once. When the executor answers, it also prints what the stop waits
for, as `Session ID is still stopping: the stop waits for …`. It asks again with
the same operation, also after a request that timed out or, up to three times in a
row, a dropped connection, through a new one, until the session stops. More
drops in a row end the command with a retry hint naming the operation. The executor carries the stop on while the CLI is away
([request timeouts](cluster-executors.md#request-timeouts-and-dropped-connections)). It then prints `Stopped
session ID; its work is kept.` and the commands that continue it there
(`sproozi resume ID --cluster`) or bring it here (`sproozi pull ID`). Ctrl-C
leaves the session `stopping` and ends with a retry hint naming the
operation.

`resume ID --cluster` starts a new execution from the last checkpoint with a
fresh deadline and allowance, and attaches unless `-d`. Each resume is a new
operation; a resume whose outcome is unknown ends with a retry hint naming
it. It takes no agent arguments after `--`.

`rm ID --cluster` deletes a cluster's `retained`, `failed`, `cancelled` or
`pulled` session and everything its [cluster
executor](cluster-executors.md#removing-sessions) keeps for it, and prints
`Deleted session ID from cluster NAME.` It refuses a session that is
starting, running, stopping, has unfinished work or is being pulled, with
these replies, which name the commands with `--cluster`. They are not the
replies `rm` gives on this machine, which come from the table
[above](#stopping-removing-and-recovering): `session ID is running; stop it with "sproozi stop ID
--cluster" or "sproozi cancel ID --cluster" first`, `session ID has unfinished
work (PHASE); run "sproozi recover ID --cluster", then remove it`, `session ID
is PHASE; wait for it to finish, then remove it` and `session ID is still
being pulled; finish with "sproozi pull ID" before removing it`. A task takes
no `stop`; one that is `active` while its turn runs, or `stopping` while its
answer is recorded, gets `session ID is a task that is still running;
wait for it to finish, or cancel it with "sproozi cancel ID --cluster", then
remove it`. A session another, unstarted session starts from (`run --cluster
--workspace-from`) is kept until that one starts: `session OTHER starts from
session ID and has not started yet; wait for it to start, or cancel it with
"sproozi cancel OTHER --cluster", then remove session ID`. Removing a removed
session succeeds, so a removal whose outcome is unknown ends with `run
"sproozi rm ID --cluster" again`. Removal does not wait for other sessions.

A `pulled` session is removed from the cluster only when the Sproozi service
on this machine holds it as pulled, because the cluster then no longer
answers a claim the service repeats after a lost reply. So remove the
cluster's record (`rm ID --cluster`) before the local one (`rm ID`): once the
machine that pulled a session no longer holds it, the cluster's record cannot
be removed. Otherwise `rm --cluster` refuses:

| Reply | Cause | Run |
| --- | --- | --- |
| `session ID was pulled from the cluster, and the Sproozi service on this machine is not running, ...` | The command cannot ask the service. | `sproozi service start`, then `rm` again. |
| `session ID was pulled from the cluster, but the Sproozi service on this machine does not hold it, so the cluster's record cannot be removed from here: ...` | Another machine pulled it, or this machine already removed its copy. | `rm --cluster` on a machine that still holds it; if none does, the record stays. |
| `session ID is still being pulled to this machine; finish with "sproozi pull ID", then remove it` | The pull's claim is not recorded here yet. | `sproozi pull ID`, then `rm` again. |

When the executor is full it refuses `run --cluster` and `resume ID --cluster`
and says which bound it reached, and a session at its own cap of executions
or operations refuses `resume` or `stop` the same way; nothing changed, so
there is no retry hint.

| Error | Cause | Run |
| --- | --- | --- |
| `a --cluster run needs --repository NAME or --project ID: ...` | Neither was given. | Add the approved repository or project. |
| `a --cluster task works in the cluster's approved repository; leave out PATH, ...` | `PATH` with `--task`. | Leave out `PATH`, or `--task` for an interactive session. |
| `--detach applies to an interactive --cluster run; a task runs without a terminal` | `-d` with `--task`. | Leave out `-d`. |
| `--include-ignored applies only to a PATH this command uploads; ...` | `--include-ignored` without `PATH`. | Give `PATH`, or leave the flag out. |
| `the workspace packs to more than the N MiB the cluster accepts (its maxCheckpointBytes): ...` | The packed copy of `PATH` is larger than the executor allows. The cluster also refuses one that holds more than its sandbox workspace. | Ask the administrator to raise `maxCheckpointBytes`, or start from the approved repository without `PATH`. |
| `... the cluster executor NAME refused an interactive session; an executor older than this release does not know them, so update the executor ...` | The executor answered `invalid_request` to an interactive run. | Update the executor, or give `--task`. |
| `... the cluster executor NAME runs HARNESS, not REQUESTED; give --harness HARNESS, or choose the executor for REQUESTED with --namespace ...` | Each executor runs one harness, and `--harness`, or this machine's harness, names another. | Give `--harness HARNESS`, or `--namespace` with the namespace of the executor for `REQUESTED`. |
| `... the cluster executor NAME refused a HARNESS task; an executor older than this release may run no HARNESS tasks ...` | A task for an executor of the same harness that refused it, such as a Claude Code executor from before Claude Code tasks. | Update the executor, or leave out `--task`. |
| `... does not run interactive sessions for HARNESS; update the executor, ...` | The executor answered `unsupported` to an interactive session of its own harness. | Update the executor, or give `--task`. |
| `the cluster executor NAME is older than "sproozi stop --cluster"; update the executor ...` | The executor has no `stop`, `resume` or `attach` route. | Update the executor, or `sproozi pull ID`. |
| `the cluster executor NAME is older than "sproozi rm --cluster"; update the executor ...` | The executor has no `remove` route. | Update the executor. |
| `Cluster executor full: it keeps its maximum number of sessions; remove sessions you no longer need with "sproozi rm ID --cluster", then retry: ...` | The executor keeps 1024 sessions. | `sproozi ls --cluster`, then `sproozi rm ID --cluster` for sessions you no longer need. |
| `Cluster executor full: what it keeps, plus the room its unfinished sessions and this request may still need, would exceed its retainedBytes; ...` | What the executor keeps, plus what its unfinished sessions and this request may still keep, exceeds [`retainedBytes`](cluster-executors.md#retention). | `sproozi rm ID --cluster`, stop running sessions, or ask the administrator to raise `retainedBytes`. |
| `This session has run its maximum number of executions, so it cannot be resumed again there; ...` | `resume --cluster` of a session resumed 255 times. | `sproozi pull ID`, or start new work. |
| `This session has used its maximum number of stop and resume operations; ...` | `stop` or `resume --cluster` of a session with 1024 of them. | `cancel`, or `sproozi pull ID` once it is stopped. |
| `session ID is a task, which stops by itself when it completes; ...` | `attach`, `stop` or `resume` of a task. | `sproozi status ID --cluster`, or `cancel`. |
| `session ID is running; attach to it with "sproozi attach ID --cluster", or stop it ...` | `resume` of a running session. | `attach`, or `stop` then `resume`. |
| `session ID is stopped; "sproozi resume ID --cluster" continues it` | `attach` or `stop` of a `retained` session. | `sproozi resume ID --cluster`. |
| `session ID has unfinished work (PHASE); run "sproozi recover ID --cluster" to finish it` | An interrupted stop or cancellation. | `sproozi recover ID --cluster`. |
| `session ID was pulled to a machine; continue it there with "sproozi resume ID"` | The session left the cluster. | `sproozi resume ID` on that machine. |

## Status and listing output

`status ID` prints the session, harness, phase, placement and, while the
session runs, its deadline, or `none` when it has none. `sessions` prints a table with `ID` (the first 8
characters), `HARNESS`, `PHASE`, `PLACEMENT` and `DEADLINE`, plus `LISTED BY`
when rows come from more than one catalogue. The deadline is shown while the
session is starting, running or stopping gracefully: phases `preparing`,
`activating`, `active` and `stopping`. Any other phase shows `-`: a stopped or cancelled session,
because its last execution's deadline no longer applies, and an interrupted
stop or cancellation (`unknown-stop`, `unknown-usage`, `cancelling`), which
`sproozi recover ID` finishes. A running session without a deadline shows
`none`.

A cluster executor reports the same phases for the work it owns, derived from
its execution journal, plus two for a pull
([ADR 0057](../adr/0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md)):

| Cluster phase | Meaning |
| --- | --- |
| `preparing` | The executor is capturing the task's input or preparing its first visit. A failed preparation keeps this phase with a problem; `recover ID --cluster` retries it. An interactive session still preparing when its deadline passes becomes `retained` with the problem `the deadline passed before it started`, keeping its last checkpoint; `resume ID --cluster` continues it. One whose sandbox can never start, such as an AgentRun that failed before its Pod, becomes `retained` at once, deadline or none, with the problem `it can never start: ` and the run's phase, `Ready` reason and message ([ADR 0067](../adr/0067-a-start-ends-when-its-run-has-ended.md)). A queued or quota-blocked run is not ended: a task stays `preparing` with no problem until its Pod runs or its deadline passes, and an interactive session's start gives up waiting after 2 minutes with the `unavailable` problem, which `recover ID --cluster` retries. |
| `activating`, `active` | The sandbox is being admitted, or the session runs. A task stays `active`, with no problem, until its own turn completes. |
| `stopping` | The session is stopping: a task's turn completed and the executor is stopping its sandbox and recording its answer, or an interactive session's stop waits for the agent, with a problem that says what for and what you can do. |
| `unknown-stop` | The placement has not proved the sandbox stopped. The executor retries by itself, waiting one second and doubling up to a minute; `recover ID --cluster` retries now. |
| `unknown-usage` | The sandbox stopped, but its usage is not finalized. The executor retries as for `unknown-stop`. |
| `cancelling`, `cancelled` | A cancellation is in progress, or finished. A task whose deadline passed before it started is `cancelled` with the problem `the deadline passed before it started`. A task whose sandbox can never start is `cancelled` at once, deadline or none, with the problem `it can never start: ` and the reason; until the executor has shown that nothing runs, the problem ends `and tries again`, and the executor recovers it after its backoff, one second doubling to at most a minute, unless the problem names a cause only an administrator can clear, when it waits for `recover`. |
| `retained` | The writer stopped, usage is finalized, the checkpoint is kept and the task's untrusted final answer is recorded. It can seed fresh work or be pulled. |
| `failed` | The agent exited with a failure, or the task stopped with nothing to keep. |
| `exporting`, `pulled` | A machine began to pull the session, or pulled it. |

`cancel ID --cluster` of a `retained` session is refused: its result is kept.

Cancelling a session whose cluster sandbox has not started yet ends it
`cancelled`: its run may be waiting under a concurrency cap, admitted with
no Pod, or failed before its Pod. The executor cancels the visit's
registration and run and waits until the controller ends the run. A Pod that
appears meanwhile is stopped and must be observed terminated first, as for
any cancellation. One attempt waits at most 30 seconds, so a Pod that takes
its whole termination grace needs a second `recover`. The cancellation
stays unfinished (`unknown-stop`), and `recover ID` (or `recover ID
--cluster`) resumes the same cancellation, in these cases only. A session the
executor owns shows the executor's own problem; a session that moved there
from this machine shows only the executor's answer.

| Problem of a session the executor owns contains | A session moved from this machine shows | Cause | Run |
| --- | --- | --- | --- |
| `the controller has not ended it, so its Pod may still be created` | `session profile: unavailable (HTTP 503)` | The run is cancelled, but the Sproozi controller has not reconciled it within the 30 seconds. | Check the controller is running, then `recover`. |
| `writer fence remains unknown`, or `absent Pod has no retained writer fence` | `session profile: unavailable (HTTP 503)` | A Pod appeared and its agent container was not seen to stop within the 30 seconds, for example because its node is unreachable or the container never started. | Restore the node, then `recover`. |
| `the session registration … was deleted, so its Pod cannot be fenced`, or `AgentRun … now has UID …; an administrator replaced it`. For a start, the problem begins `it can never start: ` and says, after `the executor cannot show that nothing runs there: `, which of these it is and what clears it; the executor logs it once and stops driving the session. | `session profile: conflict (HTTP 409)` | An administrator deleted the visit's registration or replaced its run. The message names the Pod label to check. | A replaced run: an administrator confirms no Pod of the bound run remains and deletes the replacement AgentRun, then `recover` ends the start. A deleted registration: the executor can never show the end; the session stays `preparing`, or `unknown-stop` after `cancel`, and no owner command ends it. |
| `… is active, not a preparation` (or `stopping`, `stopped`, `cancelled`) | `session profile: conflict (HTTP 409)` | The visit may already have run, so it is not cancelled as a preparation. A coordinator never asks this; it points to a defect. | Report it. |
| `the retained record of visit … ` followed by what it contradicts, ending `cancel this session` or `stop or cancel this session` | `session profile: conflict (HTTP 409)` | The executor's own record of the visit contradicts itself or the visit's registration: a corrupt write, a hand edit or an older executor. Nothing starts from it again ([ADR 0066](../adr/0066-a-contradicted-retained-record-refuses-work-and-never-blocks-an-end.md)). | `cancel` (or `stop` an interactive session), then `rm`. If the visit had stopped and the executor lost the checkpoint its stop kept, neither works until the executor's storage is restored. |
| `it can never start: AgentRun … failed before its sandbox started: REASON: MESSAGE` (or `was deleted`, `was cancelled`, `timed out`, or `the session registration … is cancelled`) | `session ID can never start at its destination: …, so it is stopped with its work kept` | The run ended, or lost its registration, before its Pod existed; the `Ready` reason says why ([AgentRun reasons](agentrun.md#ready-condition-reasons)). Retrying the same start cannot help ([ADR 0067](../adr/0067-a-start-ends-when-its-run-has-ended.md)). | Fix the cause, then `resume` (an interactive session) or submit the task again. |
| — | `session profile: unavailable (HTTP 409): the cluster executor answered "refused"` | This Sproozi is older than the executor and does not know the refusal. | Update Sproozi, then `recover ID`. |
| — | `the cluster executor cannot abort a preparation that has not reported its Pod; it is older than this Sproozi` | The executor is from before this release. | Update the executor, then `recover ID`. |

With `--json`, `status` and the session commands print the session:

| Field | Meaning |
| --- | --- |
| `id` | Session ID. |
| `executionId` | Current or last execution. A `resume` gets a new one. |
| `allocationId` | Current or last visit to a placement. |
| `incarnation` | The backend's identity for the exact container or Pod. |
| `threadId` | The harness conversation ID. It is not a command operand or a credential. |
| `harness`, `phase`, `deadline` | Agent, lifecycle phase and the current execution's deadline, absent when it has none. |
| `placement` | Where it runs or last ran: `local` for this machine, or a cluster's placement name. |
| `ownership` | Who owns it; see below. |
| `omitted` | The workspace entries the stop that made its checkpoint left out: `count`, and up to 20 `listed`, each with `path` and `reason`. Absent when nothing was left out. |
| `problem`, `next` | Only of a session [with a file that can't be used](#damaged-sessions): why, and what gets out of it. |
| `stillRunning` | `true` for such a session while it has a container running on this machine. |
| `remoteUnknown` | `true` for a session that can't be used whose [remote control](#remote-control) may still be on. |
| `clusterUnknown` | `true` for a damaged session that may still run in a cluster, because the file that would tell is lost. |
| `session` | The full execution journal, for detailed inspection. `initialStage` repeats `phase`. |

`sessions --json` writes one document with `sessions`, `executors` and
`truncated`. It asks at most 32 catalogues at once, five seconds each, and
returns at most 512 rows sorted by catalogue and ID.

```json
{
  "sessions": [],
  "executors": [
    {"executor": "engineering", "availability": "available"},
    {"executor": "local", "availability": "unavailable", "error": "service_not_running"}
  ],
  "truncated": false
}
```

An unavailable catalogue's `error` is `service_not_running` when this
machine's service is not running, otherwise one of the
[work outcome codes](#handle-work-outcomes). Rows from catalogues that
answered are still listed and the command succeeds, naming each one that did
not on standard error. A cluster that could not be reached at all has
`context` in place of `executor`, and standard error says `Not listed: cluster
(context sproozi) is unreachable: …` with the cause and its fix. When none
answers, `sessions` fails with the reason.

| `executor` | `ownership` | Meaning |
| --- | --- | --- |
| `local` | `local` | This machine owns the session: you ran it here, or a pull finished. |
| `local` | `pulling` | A pull is under way; run the same `pull` again to finish it. |
| a cluster, such as `engineering` | `cluster` | That cluster owns it. Use the command with `--context` for that cluster, or pull it. |
| a cluster | `local` | The cluster's record of a session pulled to a machine, in phase `pulled`. Use the `local` row. |

## Handle work outcomes

A cluster returns one of these error codes. The CLI shows the code and HTTP
status, never upstream error bodies or private transport details.

If status says `unavailable`, Sproozi can't yet confirm that the agent stopped
or how much it used. Run `recover` before starting new work.

| Code | HTTP status | Next step |
| --- | --- | --- |
| `invalid_request` | 400 | Check the session ID and the task options. |
| `denied` | 403 | Check credentials and the approved repository and capabilities. |
| `conflict` | 409 | Check status and retry the original operation. |
| `expired` | 410 | Check status before requesting new work. |
| `unsupported` | 422 | Check agent support and checkpoint compatibility. |
| `unavailable` | 503 | Restore connectivity or storage, check status, then retry the same operation. |

Neither `unavailable` nor `unsupported` lets you start the work elsewhere,
refunds usage or extends the deadline. Sproozi never treats an unknown
filesystem or transport error as a rejection or as proof that nothing is
running.
