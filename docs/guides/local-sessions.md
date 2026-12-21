# Run Codex, Claude Code or Copilot locally with Docker

This guide sets up Sproozi on one computer and runs Codex, Claude Code or
GitHub Copilot CLI in a restricted Docker container. You need a running Docker
engine; you do not need a Sproozi checkout, Go, OpenSSL, Python, kubectl or a
Kubernetes cluster. OpenCode and Hermes run only on Kubernetes; see
[harnesses](../reference/harnesses.md).

`sproozi init` sets up everything: the agent image, a private Docker network,
a certificate authority, your provider key, the configuration and a background
service. An agent can instead use your own subscription; see
[Choose how an agent signs in](#choose-how-an-agent-signs-in). It reports ready only after a test container verifies the gateway's
identity and fails to reach the internet, the provider directly, other gateway
ports, cloud metadata, direct DNS and IPv6.

The [local installation reference](../reference/local-installation.md) lists
the files, defaults, limits and supported platforms.

## Before you start

- macOS with Docker Desktop, or Linux with Docker Engine, using Linux
  containers. Setup has been verified on macOS with Docker Desktop; Docker
  Engine on Linux is supported but has no recorded acceptance run yet. Windows
  needs a [hand-written configuration](windows.md).
- An OpenAI API key for Codex or Copilot, or an Anthropic API key for Claude
  Code, or the subscription you want an agent to sign in with. Setup stores a
  key for the gateway; agents never receive it.
- The Sproozi CLI from [Homebrew or a release download](install.md).

Sproozi is a preview. Read [what a container does not protect](#what-this-does-not-protect)
before using it with sensitive repositories.

## Set up

Run setup once:

```sh
sproozi init
```

In a terminal it asks which agent to set up and how that agent signs in
([the choices](#choose-how-an-agent-signs-in)), then asks for a key or token
without echoing it if you chose one. Press Enter for the first choice. Flags
answer the questions instead: `--harness codex`, `claude-code` or `copilot`
chooses the agent, and `--sign-in`, `--token`, `--chatgpt`,
`--credential-file` or `--credential-stdin` chooses how it signs in. With
both, or without a terminal, setup asks nothing; without `--harness` there it
sets up Codex. For Copilot with your Copilot plan:

```sh
sproozi init --harness copilot --sign-in
```

The output ends with:

```text
Ready. In a Git repository, start an agent with:
  sproozi run
```

Setup is safe to repeat: it reuses the same network, certificate authority,
key and configuration, and keeps values you edited. For scripts, read the key
from a file only you can read, or from standard input, and print JSON:

```sh
sproozi init --credential-file /absolute/path/to/openai-key --json
```

With `--json`, the result goes to standard output and the progress lines to
standard error. A key is never accepted as a command-line value. Setup checks it by listing
the provider's models, which makes no inference request; `--skip-credential-check`
skips that.

## Run an agent

In any Git repository with at least one commit:

```sh
cd /path/to/repository
sproozi run
```

Sproozi copies the repository's history, branches, staged and unstaged changes
and untracked files into the session. Ignored files stay behind unless you name
them with `--include-ignored`. Your directory is not changed; the agent works on
its own copy, and you [copy its work back](#copy-a-sessions-work-into-your-repository).

`run` prints the session ID and opens the agent's terminal. Press Ctrl-] to
detach; Ctrl-C reaches the agent. Detaching prints the session ID and the next
commands, and leaves the agent running until you stop it. A session has no
deadline unless you give it one: `run --max-duration 8h` for this session, or
`maxDuration` in `~/.sproozi/config.json` for every session that does not
choose. The session keeps its choice when resumed; `resume --max-duration`
changes it, and `--max-duration none` removes it. A deadline is wall-clock
time, so time the computer spends asleep counts. At the deadline the agent
stops, its files and conversation are saved, and the session is `retained`;
`sproozi resume` continues both with a new deadline. If the agent was in the
middle of a turn, the files are saved as they are on disk and the conversation
up to that point, and `status` says the turn is unfinished. A reply the agent
was still writing is lost. The service has 5 minutes after the deadline to save
the work, not counting time the computer sleeps. If it isn't running then, the
work since the last save is lost, and `status` says so. Quitting the agent itself,
with `/exit`, `/quit` or Ctrl-D, saves the same. `run -d` starts without opening the terminal.

```sh
sproozi ls            # list sessions
sproozi attach 3f2b   # open its terminal again: the start of the ID is enough
sproozi stop 3f2b     # stop after the current turn; ls then shows it as retained
sproozi resume 3f2b   # carry on later and reconnect (-d skips that); a deadline starts again
sproozi rm 3f2b       # delete a stopped session and its saved work; asks first
```

`cancel` stops a session at once and discards it: it can't be resumed, so you
lose the turns it completed too. Use `stop` to keep them, also after a turn
that failed, that you interrupted, or that spent the allowance; `resume` then
continues with a new one
([details](../reference/session-commands.md#stopping-removing-and-recovering)). The
background service only needs to run while you use sessions. These commands
start it if it is stopped; `ls` does not, and says how to start it. In `ls`,
`PLACEMENT` is where a session runs: `local` is Docker on this computer, and
any other name is a Kubernetes cluster ([placement](../../GLOSSARY.md#placement)).

Each agent uses its own default model and settings. To pass the agent's own
flags, put them after `--`:

```sh
sproozi run -- --model gpt-5.5
```

Flags that Sproozi controls, such as Codex's `--sandbox`, are refused with the
reason; the [command reference](../reference/session-commands.md#agent-arguments)
lists them.

The gateway refuses the agent's own services that Sproozi doesn't allow, and
the agents say so; both are expected and the agent still works. Claude Code
shows `Remote managed settings failed to load (access denied (403))`. Codex
may show `⚠ 1 warning` because its telemetry (`ab.chatgpt.com`) is refused;
in a real terminal, F2 shows the warning.
[Sproozi integration](../reference/sproozi-integration.md) explains how the
agent can ask why a request was refused.

To follow and prompt a session from your phone or a browser, see
[remote control](remote-control.md).

## Copy a session's work into your repository

The agent works on its own copy, and the gateway lets it push nowhere unless
you configure GitHub access, so copy its work out yourself. The session must
be running. These commands need only the CLI, Docker and Git:

```sh
cd /path/to/repository
session=3f2b
execution=$(sproozi status "$session" --json | sed -n 's/^  "allocationId": "\(.*\)",*$/\1/p')
agent=$(docker ps --filter "label=sproozi.com/execution=$execution" --filter name=-agent --format '{{.Names}}')
bundle=$(mktemp)
docker exec -i "$agent" sh -e > "$bundle" <<'EOF'
cd /workspace/session/workspace
index=$(git rev-parse --git-path index)
copy=$(mktemp -d)
if [ -e "$index" ]; then cp "$index" "$copy/index"; fi
export GIT_INDEX_FILE="$copy/index"
git add -A
work=$(git rev-parse HEAD)
if ! git diff --cached --quiet HEAD; then
  work=$(git -c user.name=agent -c user.email=agent@localhost \
    commit-tree "$(git write-tree)" -p HEAD -m "Uncommitted work")
fi
git update-ref refs/sproozi/workspace "$work"
git bundle create - --branches refs/sproozi/workspace
git update-ref -d refs/sproozi/workspace
rm -r "$copy"
EOF
git -c fetch.fsckObjects=true fetch --no-tags "$bundle" \
  "+refs/heads/*:refs/remotes/sproozi-$session/*" \
  "+refs/sproozi/workspace:refs/remotes/sproozi-$session/workspace"
rm "$bundle"
```

Your repository then has:

- `sproozi-3f2b/workspace`: the agent's files as they are now. Staged,
  unstaged and untracked changes are one commit, `Uncommitted work`, on top of
  the commit the agent has checked out.
- `sproozi-3f2b/BRANCH` for each branch in the session.

Your files, index, branches and tags are unchanged, and so are the agent's.
Run the commands again for newer work; they replace the earlier copy. Copy
when the agent is idle, or you may catch a half-written change. Ignored files
and the contents of a repository the agent cloned inside the workspace stay
behind.

Treat what you fetched as untrusted. Reading it runs nothing:

```sh
git log --stat HEAD..sproozi-3f2b/workspace
git diff HEAD...sproozi-3f2b/workspace
```

Read it in Git's default pager, `less`, which shows most terminal control
sequences in the text instead of passing them to your terminal. Before you check it out, merge it, build it or open
it in an editor, look for changes to files that run by themselves: Git hooks
kept in the repository, `.envrc`, editor tasks, build and package scripts, CI
workflows and agent instructions. If your repository sets `core.hooksPath` to
a tracked directory, a checkout runs the agent's version of those hooks; this
does not:

```sh
git -c core.hooksPath=/dev/null switch -c review sproozi-3f2b/workspace
```

Don't copy the workspace directory out with `docker cp`, and don't run Git in
such a copy: its `.git` holds hooks and configuration the agent can write, and
Git would run them on your computer. A bundle carries commits only.

To drop the copy, delete its references:

```sh
git for-each-ref --format='delete %(refname)' refs/remotes/sproozi-3f2b | git update-ref --stdin
```

### Stopped and cluster sessions

A stopped session has no container. Resume it, copy, then stop it again; this
sends the model nothing:

```sh
sproozi resume 3f2b -d
# copy the work out as above
sproozi stop 3f2b
```

Copy the work out before you stop a session whose agent has not completed a
turn: `resume` starts that one again from the workspace it began with. Copy it
before `cancel` too, because nothing can resume a cancelled session.

You can't copy from a session while it runs in a cluster: the `sproozi-cli`
account may not run commands in its Pod. Bring the session to this machine
first, with `sproozi stop ID --cluster`, `sproozi pull ID` and `sproozi resume
ID -d`, or with `sproozi move ID --local` for one you moved there. A pulled
session then belongs to this machine and can't go on in the cluster.

`sproozi rm` deletes the session's commits and files, which may exist nowhere
else. In a terminal it says so and asks first. `--yes` skips the question, and
so does `--json` or running without a terminal, so copy the work out before a
script removes a session.

## Add another agent

Each session keeps the agent it started with. To use more than one, run setup
again for each, then choose it per session:

```sh
sproozi init --harness claude-code
sproozi run --harness claude-code
```

Each agent gets its own gateway port, so a Codex container cannot use the
Anthropic key, or the reverse. The first takes 18443 and a later one the next
free port after it; `--port` picks where that agent's search starts. Codex and
Copilot can use the same OpenAI key file; setup stores a copy for each agent.

If a session is running, setup saves the change and says so. To apply it
without stopping your sessions, run `sproozi service stop --leave-running`,
then `sproozi service start`.

## Choose how an agent signs in

Each agent uses one of three ways to authenticate, chosen when you run setup
for it: an API key, a sign-in token, or its own sign-in. Codex also offers a
ChatGPT plan held by the gateway. [How credentials reach an agent](../explanations/credentials.md)
explains who holds each credential, and why a token or plan sign-in held by
the gateway may breach your provider's terms.

| Option | Setup | Who holds the credential |
| --- | --- | --- |
| API key | `sproozi init --harness NAME` (the default) | The gateway; the agent never sees it |
| Sign-in token | `sproozi init --harness NAME --token --credential-file FILE`, with a long-lived token from your provider, such as the one `claude setup-token` prints, or for Copilot a GitHub token with Copilot access | The gateway, which adds it to each request |
| ChatGPT plan, held by the gateway | `sproozi init --harness codex --chatgpt`, which opens your browser | The gateway, which refreshes it |
| The agent's own sign-in | `sproozi init --harness NAME --sign-in`, then sign in inside the first session | The agent, in a login store of its own |

Copilot with an API key calls OpenAI in its bring-your-own-key mode and needs
no Copilot plan; it uses `gpt-6.1-sol` unless you choose another model. With a
token or its own sign-in it calls GitHub's Copilot service with your plan.

### The agent's own sign-in

With `--sign-in`, sign in inside the agent's first session as you would
outside Sproozi:

- **Claude Code:** type `/login`, open the link it shows, and paste the code
  back into the terminal.
- **Codex:** choose to sign in with ChatGPT using a device code, open the page
  it shows and enter the code. The browser sign-in that returns to
  `localhost` can't reach the container. If the device code is refused, turn it
  on in ChatGPT under **Settings**, **Security**.
- **Copilot:** type `/login` and choose **Sign in with a device code**. The
  browser flow returns to `127.0.0.1` inside the container, which your host
  browser cannot reach. If you selected it, cancel and choose device code.

The agent keeps its sign-in in a [login store](../../GLOSSARY.md#login-store),
a Docker volume named after your installation, the agent and the login. Every
session of that login shares it: a sign-in or refresh in one session reaches
the others within about two seconds, and a sign-out within about four. So
signing out in one session signs all of them out: the agent asks the provider to
end the sign-in, as it does on your machine.
Sproozi never copies a sign-in from
your own machine.
The gateway forwards the sign-in to the provider, still counts every model
call against the session's budget, and refuses ChatGPT's own plugins and
connectors. The sign-in never enters a checkpoint, so a session moved to
Kubernetes signs in again there. Two things differ from a gateway-held key:

- The agent can read its own sign-in. The gateway refuses any request that
  carries it to another destination it inspects, but it can't see inside an
  encoded or split copy.
- Each refresh replaces the refresh token. If an agent keeps its own copy of
  the token rather than reading the shared file again, a second session of
  the login may need to sign in again after the first refreshed.

### Several accounts

Each agent can have several named logins, such as one for work. Set one up,
then start sessions on it:

```sh
sproozi init --harness copilot --sign-in --login work
sproozi run --harness copilot --login work
```

Without `--login`, a session uses the `default` login. `sproozi ls` shows each
session's login. A session keeps its login when it resumes or moves.

To switch an agent, run setup again and pick another choice, or give the
option you want: `--sign-in`, `--token`, `--chatgpt`, or a key through
`--credential-file`. In a terminal the first choice keeps what the agent uses
now; without a terminal, setup without any of these options keeps it.

## Add your instructions and skills

Your [profile](../reference/profile.md) is `~/.sproozi/profile`. Put
instructions for every session in `AGENTS.md` there, and agent-specific ones in
`codex/AGENTS.md`, `claude/CLAUDE.md` or `copilot/copilot-instructions.md`. Add skills as `skills/<name>/SKILL.md`.
Each launch gets a copy, so changes apply to the next session. Approved
instructions from the configuration take precedence. `sproozi doctor` checks
the profile and reports files no agent reads.

## Check and maintain the installation

`sproozi doctor` checks the installation without changing it and names the next
step for anything that fails. It reports every setting that would stop
`sproozi service run`, for each harness.

| Task | Command |
| --- | --- |
| Check everything, including each stored key | `sproozi doctor --check-provider` |
| See whether the service runs | `sproozi service status` |
| Replace a provider key | `sproozi credentials set codex` (or `claude-code` or `copilot` when it uses a key or token) |
| See which keys are stored | `sproozi credentials list` |
| Stop or start the service | `sproozi service stop`, `sproozi service start` |
| See certificate expiry and renewal | `sproozi certificates status` |

`credentials set` checks a new key with the provider before storing it, unless
`--skip-credential-check` is given; a key the provider refuses is not saved.
The gateway reads keys only when it starts. `credentials set` restarts the
service when no session is running; otherwise it says it keeps the previous key
until the sessions stop. `service stop` refuses while sessions run; stop or
cancel them first, or use `--leave-running` to let them run on until their
deadlines, or until stopped when they have none.

The service renews its certificate and rotates its certificate authority by
itself. `sproozi certificates replace-ca` is only for a lost or compromised
authority, and refuses while any session runs. The
[local installation reference](../reference/local-installation.md#certificates)
has the details.

## Troubleshooting

| Message | Next step |
| --- | --- |
| `docker: engine unavailable` | Start Docker Desktop or the Docker service, then repeat the command. |
| `root: … is a Git checkout, not a Sproozi installation` | The installation directory holds something else. Move it, or choose another with `--root`. |
| `root: … exceeds the 103-byte Unix socket limit` | Choose a shorter `--root`. |
| `network: no host address is reachable from the worker network` | A firewall may block the gateway port; choose another with `--port`. |
| `registry: pull failed` | Check registry access, or build the image with `--build SOURCE_DIRECTORY` from a release source bundle or checkout. |
| `image: … does not provide helper contract` | The image belongs to another Sproozi release. Use the release image or rebuild. |
| `provider: the provider rejected the credential` | From `init` or `credentials set`, the new key was not saved and the stored one is unchanged: check the key and run the command again. From `doctor --check-provider`, replace the stored key with `sproozi credentials set`. |
| `Not logged in · Please run /login` in Claude Code | Type `/login` in the session; see [The agent's own sign-in](#the-agents-own-sign-in). |
| `the harness sent no provider credential; sign the harness in to its model provider` | The agent has no sign-in yet. Sign in inside the session. |
| `workspace: the repository has no commits` | Make a first commit, then `sproozi run` again. |
| `workspace: byte limit exceeded` or `the workspace packs to more than ...` | The repository is bounded as a save is: what it holds by `local.volumeBytes`, its packed file by `local.maxCheckpointBytes`. The message names whichever it passed and how to raise it, or, at its highest value, what to leave out. |
| `the Sproozi service is not running, so this machine's sessions can't be listed` | Run `sproozi service start`, or any session command. |
| `doctor` shows `restart pending` | You added an agent or key while sessions ran. Stop them, then `sproozi service stop` and `sproozi service start`. |
| `setup at … is incomplete` | `init` stopped part-way, for example with no terminal to ask for the key. Run `sproozi init` again. |
| `provider: the provider's certificate is not trusted` | For a private endpoint, pass its CA bundle with `--provider-ca-file`. |
| `gateway.listen "127.0.0.1:PORT": address already in use` | Another program holds the gateway port. Stop it, then `sproozi service start`. |
| `service: the service exited during startup` | Read the log the message names, usually `~/.sproozi/logs/service.log`. |

## What this does not protect

- The agent can run any command inside its container, including tools that
  change its copy of the workspace. Review its changes before using them.
- Sproozi has no single command to bring the agent's changes back into your
  repository. [Copy them out](#copy-a-sessions-work-into-your-repository)
  before you remove a session; a command is
  [deferred](../explanations/future-architecture/returning-work-to-the-user.md).
- Every local session uses the same profile. It is a convenience for one user,
  not isolation between untrusted users or agents.
- The background service controls Docker. Anyone who controls your account or
  Docker engine controls Sproozi too.
- Sessions have no model token limit by default: the gateway counts usage but
  stops nothing, and the provider bills you directly. Set one in
  `allowances.model.inference` ([defaults](../reference/local-installation.md#defaults)).
  A limit is an accounting limit, not a guarantee against provider spend. The
  monetary allowance is unbounded unless you configure pricing and a bound.

## Remove the installation

[Copy out](#copy-a-sessions-work-into-your-repository) any work you want to
keep. Delete your sessions with `sproozi rm`, stop the service, then remove the
installation's Docker volumes, network and directory (`~/.sproozi` unless you
chose another with `--root`). `sproozi doctor` names the network, `sproozi-ID`;
the volumes, including each login store, start with the same name:

```sh
sproozi service stop
docker volume rm $(docker volume ls -q --filter name=sproozi-ID)
docker network rm sproozi-ID
rm -rf ~/.sproozi
```

These commands never touch Docker resources Sproozi did not create. Removing
the volumes signs every agent out; deleting the directory removes saved
sessions, provider keys and the certificate authority.
