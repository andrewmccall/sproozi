# Local installation

`sproozi init` sets up a local installation from a running Docker
engine. This page lists what it creates, its defaults and limits, and the
supported platforms. The [local sessions guide](../guides/local-sessions.md)
walks through setup and daily use. [ADR 0029](../adr/0029-local-provisioning-and-lifecycle.md)
records the design decisions.

Local setup never reads kubeconfig, discovers cluster contexts, installs CRDs
or contacts a Kubernetes API.

## Installation root

Every command finds the installation the same way: `--root PATH`, else the
`SPROOZI_ROOT` environment variable, else the root `init --root PATH` recorded
in the platform user configuration directory as `sproozi/root`, else
`~/.sproozi`. A root chosen by `SPROOZI_ROOT` is not recorded. The
configuration is always the root's `config.json`.

The root must be new, empty or an existing installation: setup refuses a Git
checkout and a directory holding other files, with a `root` error that suggests
`--root`. It never asks you to change such a directory's permissions.

| Path | Contents | Reaches workers |
| --- | --- | --- |
| `config.json` | Service configuration. You may edit tunable values; setup keeps them. | No |
| `config.json.backup-*` | The previous configuration, saved before setup changes it. | No |
| `installation.json` | Provisioning journal: installation ID, Docker endpoint, image, network, gateway address and harnesses. | No |
| `profile/` | Your [profile](#profile): instructions and skills for every session. | A copy at each launch |
| `credentials/` | Provider keys, one file per provider, and `PROVIDER-ca.pem` copies of `--provider-ca-file` bundles. | No |
| `pki/` | Certificate authority keys, the serving leaf, trust generations and the trust-consumer record. | Only the public trust bundle |
| `state/` | Journals, accounting, grants, placement records, retained checkpoints, the [ID that names this machine's pulls](session-commands.md#cluster-commands) and the control socket. Do not use a copy of it on a second machine. | No |
| `docker-cli/` | A private Docker CLI configuration with no registry credentials. | No |
| `logs/service.log` | Service log. | No |
| `service.pid` | Written only by earlier releases' `sproozi service start`. `service status` and `service stop` read it only for a running service of such a release, which does not name its own process; `service stop` removes it. | No |
| `restart-pending` | Why the running service still uses earlier settings, written when `init` or `credentials set` could not restart it over running sessions; starting the service removes it. `doctor` and `service status` report it. | No |

Directories are created with mode `0700` and files with `0600`. Setup and the
service refuse existing paths with broader permissions, a different owner or a
symbolic link, and never repair them.

The Unix control socket path, `state/control.sock`, must be at most 103 bytes.
Setup fails early with a `root` error when a long `--root` would exceed that.

### Held clean-up

The service deletes checkpoints that no session needs any more. While a session's
[file can't be used](session-commands.md#damaged-sessions) it can't tell which those are, so it
deletes none. Stopping and resuming other sessions still works, but uses more of
`local.retainedBytes` each time. `sproozi doctor` fails with a `storage` check for
each such session, and `sproozi service status` prints `Clean-up held:`.

Run the command that the check names, `sproozi rm ID`. It deletes that session and
what is left of its work, and clean-up goes on at once. To keep the session instead,
restore the file that the check names from a backup; clean-up then goes on within
five minutes.

If the file may be whole, the session isn't damaged, and `rm` refuses it. The check then
names what makes the file usable again, such as `chmod 600 FILE` or `update Sproozi`.

The check also names a file in `state/docker*/` that can't be used or deleted. It
keeps only its own visit's files. Restore it from a backup, or, if no session needs
it, move it out of the folder.

### Refused placement records

The service checks each Docker placement record in `state/docker*/` every time
it reads or writes one: the record's phase must be a known one, and the flags
it carries must fit that phase (ADR 0058). A record that fails the check is
refused rather than repaired, and each command that reaches that visit's
placement fails with `docker placement record for execution NAME is invalid:
REASON`. `stop`, `cancel` and `recover` cannot finish the session, and `rm`
refuses it, because nothing can prove the agent stopped or its usage settled
without the record.

Sproozi is an unreleased preview, so earlier records are not migrated
([ADR 0018](../adr/0018-coordinator-owns-every-visit.md#tradeoffs-and-consequences)).
A refused record is not edited by hand. Either restore the file from a backup,
or discard the local sessions:

1. Stop the service with `sproozi service stop --leave-running`; a plain
   `stop` refuses while the session counts as running.
2. Remove the visit's containers and workspace volume. `NAME` is the value in
   the error: `docker rm -f NAME-agent NAME-helper NAME-anchor`, then
   `docker volume rm NAME-workspace`. Every session's containers carry the
   label `sproozi.com/launch`; `docker ps -a --filter label=sproozi.com/launch`
   lists any others to remove the same way.
3. Delete `state/`. This discards every local session, its checkpoints,
   accounting and grants; the service creates an empty `state/` when it starts.
   A session this machine pulled from a cluster cannot be pulled again.

## What setup does

Each step records its result in `installation.json`. One `setup.lock` prevents
concurrent runs. A repeated or interrupted run reuses the recorded network,
certificate authority, credentials and configuration.

| Step | Behaviour |
| --- | --- |
| Questions | Before any step, when standard input and standard error are terminals and `--json` is not given: without `--harness`, asks which agent to set up; without `--sign-in`, `--token`, `--chatgpt`, `--credential-file` or `--credential-stdin`, asks how it signs in, offering first to keep an agent's current choice. Enter picks the first choice; Ctrl-C ends setup before it changes anything. Without a terminal, a missing `--harness` means `codex`. |
| Docker | Uses `docker` from `PATH` and the current context's local Unix socket. Remote TCP engines are rejected. The engine must run Linux containers. |
| Image | Reuses the recorded image, unless `--image` or `--build` asks for another or an upgraded CLI release has another; see [Change the agent image](#change-the-agent-image). The first run pulls the native image digest built into the CLI release, or uses `--image REPOSITORY@sha256:DIGEST` or a local `sha256:` content ID, or builds with `--build SOURCE_DIRECTORY`. The image must report helper contract `1`. |
| Network | Creates or reuses the bridge network `sproozi-ID`, labelled `sproozi.com/installation=ID`. Docker chooses a subnet that does not overlap its other networks. A same-named network that this installation does not own is rejected. |
| Gateway address | Serves a one-time value from the host and fetches it from a container on the network. It tries, in order: host loopback reached through the engine's host name, the bridge gateway address, then each of those on all interfaces. The first address that works is recorded. |
| Credentials | With `--sign-in`, stores no key: the harness signs in to its own provider account in its first session. Otherwise stores the provider key from a hidden prompt, `--credential-file` or `--credential-stdin`; Ctrl-C at the prompt ends setup without saving a key. With `--provider-ca-file`, copies that PEM bundle to `credentials/PROVIDER-ca.pem` and points the harness's gateway at the copy; a later run with the flag replaces it. It lists the provider's models to check a new key before storing it, unless `--skip-credential-check` is given, so a key the provider refuses leaves the stored one in place. |
| Certificates | Creates the certificate authority and a serving leaf covering the gateway address and the enabled provider authorities. |
| Configuration | Writes `config.json`. On a later run it adds a new harness and keeps every other value. It refuses, naming each setting, when the existing configuration's network, gateway address or another setting that setup fixed differs from the installation, or when `--instructions-file` holds other approved instructions than the saved ones. |
| Service | Starts `sproozi service run` detached from the terminal. After a configuration or credential change it restarts the service only when no session is running; otherwise it saves the change, skips the readiness check and prints `Saved. N session(s) are running, so the service keeps its previous settings; ...`, naming `sproozi service stop --leave-running` and `sproozi service start` to apply them, and exits 0. |
| Readiness | For each harness, starts a network anchor and a restricted worker on the network and verifies the gateway's TLS identity. It then confirms the worker cannot reach a public address, either provider directly, another gateway port, cloud metadata, direct DNS or IPv6. |

On Docker Desktop, workers reach the gateway at the engine's host address and
the gateway listens only on `127.0.0.1`. On Linux Docker Engine it listens on
the bridge gateway address. A wildcard listener is used only when neither works;
`sproozi doctor` then warns and names the ports to restrict in the host firewall.

## Defaults

Setup writes these starter values. Edit them in `config.json`, then restart the
service with `sproozi service stop` and `sproozi service start`.

| Setting | Default |
| --- | --- |
| Execution deadline (`maxDuration`) | None: a session runs until you stop it. Set a Go duration such as `"8h"` for a default deadline on every run and resume; `run` and `resume` override it with `--max-duration`. There is no upper limit. Installations set up before this change keep the `"30m"` they were given. |
| Worker CPU, memory, processes | 1 CPU, 1 GiB, 256 |
| Checkpoint helper | 0.5 CPU, 128 processes, and 512 MiB of memory or the volume and 256 MiB, whichever is more: a resume's files are in the volume's memory, which counts as the helper's |
| Network anchor | 0.1 CPU, 64 MiB, 32 processes |
| Managed workspace volume (`local.volumeBytes`) | 512 MiB, at most 4 GiB, in memory. A saved session holds at most this much, and a resume refuses one that holds more, naming the setting. The service takes a new value only while no session has containers: stop the running ones first. |
| Maximum checkpoint (`local.maxCheckpointBytes`) | 64 MiB, the highest value home accepts; 32 MiB before 0.4.0. It bounds the saved file after compression: conversation text packs to a fraction of its size, images and Git's history hardly at all. A stop leaves out what doesn't fit and names it ([the two limits](session-commands.md#stopping-removing-and-recovering)). It bounds the packed workspace at `run` the same way, while `local.volumeBytes` bounds what that workspace holds. |
| Retained checkpoint storage (`local.retainedBytes`) | 512 MiB; at least twice the maximum checkpoint |
| Model | None: each harness uses its own default model unless `--model` names one |
| Permissions (`permissions`) | `{"account": "allow"}`. See [permissions](#permissions) |
| Model allowance | No limit; usage is still counted. Set `allowances.model.inference.units` to `{"bounded": true, "value": N}` for one. A bound must be positive; leave an allowance out to forbid its capability |
| Monetary allowance | Unbounded; a bound needs administrator pricing |
| External services | Model inference only |
| First gateway port | 18443; each further harness uses the next free port |
| Approved instructions | A short product default, or `--instructions-file` on the first run |

### Permissions

`permissions` says what an agent that uses your own sign-in may do with your
account beyond the model. Each permission is `allow` or `deny`, and applies to
every agent:

| Permission | Omitted | What it allows |
| --- | --- | --- |
| `account` | `allow` | The agent can read your files, plan usage and account settings, as it can outside Sproozi. It doesn't cover connectors, your other sessions, or anything that sends or changes something. |

```json
"permissions": {"account": "deny"}
```

`deny` leaves the agent its model, its sign-in and
[remote control](session-commands.md#remote-control). The service refuses a name
or a value that it doesn't know. Restart the service to apply a change. Signing
out is part of the sign-in, so `deny` doesn't block it.

### Existing installations

Setup never rewrites these values in an existing `config.json`, so an
existing installation keeps its volume, checkpoint and retained limits until you
raise them. You can raise `local.maxCheckpointBytes` and change
`local.retainedBytes` while sessions exist, with `sproozi service stop
--leave-running` and `sproozi service start`. One exception: a model allowance still at the earlier default of
200,000 units becomes no limit
([ADR 0051](../adr/0051-interactive-sessions-may-run-without-a-model-budget.md)).
A session without a model limit can't move to a Kubernetes cluster, whose
ceilings need one. When a workspace exceeds the
limit, `run` names the size and `local.maxCheckpointBytes`.

An installation keeps its network and gateway address; for others, set up
another installation with `--root PATH`. Setup keeps the approved instructions of
the first run. The agent image can change, as follows.

## Change the agent image

`sproozi images prepare` makes another agent image the installation's, for every
harness: the CLI release's own, or the one `--image` or `--build` names.
`sproozi init` does the same when given `--image` or `--build`, and, without
them, when the recorded image came from an earlier release. Plain `init` never
replaces an image chosen with `--image` or `--build`.

The change is refused while a session needs the current image:

| Session | Keeps the image | Command that frees it |
| --- | --- | --- |
| Active, on this machine or in a cluster | Yes | `sproozi stop ID`, which keeps its work |
| With an unfinished operation | Yes | `sproozi cancel ID` |
| Damaged: its record can't be read | Yes | `sproozi rm ID` |
| Stopped or failed, wherever it ran | No: a resume uses the new image | |
| Cancelled, or an unfinished pull | No | |

The agent in the new image opens the conversations that an earlier one wrote. If you
choose an image with an older agent, check that it can read them.

A session starts only in an image from 0.4.0 or later. `sproozi run` and
`sproozi resume` refuse an earlier one, with nothing created or lost, and name this
command.

The refusal names each session and its command. It also waits for the service
to finish removing the containers and workspaces of sessions that ended.
`images prepare` reports `prepared but not in use` and exits 0; `init` fails
when you asked for the image, and otherwise says so, keeps the current image and
goes on.

An idle running service is stopped for the change and started again, even with
`--no-service`. No service, and so no session, can start during the change.

The image is recorded in `installation.json` first and then in `config.json`,
which is what sessions run. If the change is interrupted between them, or an
earlier release left them different, `doctor` fails with an `image` check that
names both images. Repeat `sproozi images prepare`, or run `sproozi init`, to
finish the change; if a session still needs the configured image, the
installation goes back to recording that one.

`sproozi images status` shows the installed image and the release's. When an
upgraded release has another image, `sproozi run` and `sproozi resume` print one line about it on
standard error, except with `--json`, and `doctor` names it in its `image`
check.

## Harnesses

Each harness is a separate local placement with its own gateway port, grants
and provider credential. The first harness is the configuration's `local` placement;
later ones are listed under `harnesses`. Every placement shares the image,
network, gateway address, limits, allowances and certificate authority.

| Harness | Placement | Provider | Provider credential |
| --- | --- | --- | --- |
| `codex` | `local` when first, otherwise `local-codex` | `https://api.openai.com` | Key file `credentials/openai`; `--token` stores a sign-in token there; `--chatgpt` keeps a ChatGPT plan sign-in in `credentials/chatgpt-session.json`; `--sign-in` uses Codex's own sign-in in its login volume |
| `claude-code` | `local` when first, otherwise `local-claude` | `https://api.anthropic.com` | Key file `credentials/anthropic`; `--token` stores a sign-in token there; `--sign-in` uses Claude Code's own sign-in in its login volume |
| `copilot` | `local` when first, otherwise `local-copilot` | With a key, `https://api.openai.com`; with `--token` or `--sign-in`, GitHub's Copilot service, `https://api.individual.githubcopilot.com` | With a key, key file `credentials/openai`; `--token` stores a GitHub token in `credentials/copilot`; `--sign-in` uses Copilot's own sign-in in its login volume |

`--provider-url` and `--provider-ca-file` select a private HTTPS provider
endpoint for the harness being added. The CA bundle is public, so its source
may be readable by anyone, but setup refuses one every account can write. The
gateway reads only the private copy. Codex receives `OPENAI_API_KEY` as a
placeholder; the gateway replaces it with the stored key on approved requests.

`providerTokenKind` says what `providerTokenFile` holds: omitted for an API
key, `token` for a sign-in token the gateway sends as a bearer (with
Anthropic's OAuth beta header for Claude Code), or `chatgpt` for a ChatGPT plan
sign-in the gateway refreshes
([ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md)).
The gateway refreshes a ChatGPT sign-in with `auth.openai.com`: it never
follows a redirect and doesn't use `--provider-ca-file`
([ADR 0069](../adr/0069-a-failed-chatgpt-refresh-is-remembered.md)).

The gateway's own connections, to providers, the refresh, GitHub, MCP servers
and a configured Kubernetes API, use `HTTPS_PROXY`, `HTTP_PROXY` and
`NO_PROXY`, or their lower-case forms, by Go's rules
([ADR 0075](../adr/0075-gateway-connections-use-the-standard-proxy-variables.md)).
The service reads them from the environment of the command that started it,
such as `sproozi service start` or setup, and keeps them until it restarts; a
variable exported later in another shell has no effect.
`sproozi service status` and `sproozi doctor` show the proxy in effect by
scheme, host and port, and `doctor` says when the current shell's variables
would give a restarted service another one. The service does not start when a
value can't be used exactly, such as a SOCKS proxy; the reasons and messages are
in [gateway proxy settings](required-secrets-and-config.md#gateway-proxy-settings).
`sproozi init`'s provider check takes the same path as the gateway. A
debugging proxy whose CA is in your keychain reads every provider key it
carries; see [security hardening](security-hardening.md#outgoing-proxy).

The gateway connects to a provider as the Kubernetes gateway does: it waits up
to 4 minutes 50 seconds for the provider's response headers, gives up on a
connection that takes longer than 30 seconds to open, and uses HTTP/2 when the
provider offers it. A GitHub or GitHub App token call ends after 4 minutes 50
seconds. See
[long model calls](../guides/model-provider-auth.md#long-model-calls).

With `--sign-in` the configuration has no `providerTokenFile`, and the agent
receives no placeholder key. Its sign-in lives in a persistent Docker volume,
created on its first session and labelled `sproozi.com/login=<harness>`. The
helper image prepares it as an empty mode-0600 file owned by the agent user,
and every session of that agent mounts that one file in its native home
(`/workspace/session/claude/.credentials.json` or
`/workspace/session/codex/auth.json`); no other container mounts it. Removing
the installation leaves the volume; `docker volume rm` deletes the sign-in.
The gateway forwards the sign-in on every host of the agent's provider
(`api.anthropic.com`; `api.openai.com` and `chatgpt.com`), relays only its
sign-in and refresh requests on `platform.claude.com` or `auth.openai.com`,
and covers those hosts in its certificate. On `chatgpt.com` it relays only
`codex/models`, `wham/accounts/check` and `wham/settings/user` besides model
calls. Setup again with a key
(`--credential-file`, `--credential-stdin` or the prompt) switches the harness
back to a gateway-held key; setup without either keeps its current choice.

## Profile

`profile/` is your [profile](profile.md): `AGENTS.md` for every harness,
`codex/AGENTS.md` and `claude/CLAUDE.md` for one harness each, and
`skills/<name>/`. Setup creates the empty folders. The service archives the
profile for every launch and sends it with the launch configuration; nothing in
the running container can change your folder. `sproozi doctor` checks the
profile, warns when it nears the size limit and lists entries no harness reads.

## Certificates

| Setting | Value |
| --- | --- |
| Key type | ECDSA P-256 |
| Certificate authority lifetime | 1 year |
| Serving leaf lifetime | 30 days, never past its authority's expiry |
| Leaf renewal | After two thirds of its lifetime |
| Routine rotation | Begins 60 days before the authority expires |
| Check interval | Every minute while the service runs, and at startup |

`sproozi certificates status` reports the serving and trusted generations, the
issuer fingerprint, expiry and renewal times, and any running sessions a
rotation is waiting for. The trust bundle contains certificates only. Sproozi
never adds its authority to the host's trust store, and the authority never
verifies upstream providers.

A missing or unreadable authority key, or a lost `pki/state.json`, stops
renewal and new launches; it never creates a replacement automatically. After a
switch, the service checks its own listeners against the new trust before it
retires the previous authority. `certificates replace-ca` creates a new
authority, trusts only it and destroys every older key. It refuses while a
session is active or a container still runs on the installation's network,
because those would lose trust in the gateway. A retired authority's key, a
superseded serving certificate's key, or the files of an authority an
interrupted command created but never recorded, are destroyed at the
service's next start or check.

A `pki/state.json` that no [rotation phase](../../GLOSSARY.md#rotation-phase)
describes, or an authority certificate, trusted or kept as history, that is
not the one it records, is refused with an error that names what is wrong and
begins `pki: corrupt state:` or `pki: certificate authority files do not match
state:`. `sproozi certificates status` and `sproozi doctor` print it; the
service will not start, and a running service logs `Failed to maintain
gateway certificate` with it every minute, keeps serving its current
certificate until it expires without renewing it, and refuses new launches.
Every certificate command but `replace-ca` refuses the store and changes
nothing. Restore `pki` from a backup, or run `sproozi certificates
replace-ca`: it numbers the new authority after every generation in the record
or the directory, retires all of them, destroys every earlier authority and
serving key and keeps earlier certificates as history. It refuses only a
`state.json` it cannot parse, or one written by a different record version.

A trusted authority's key is read only by the step that uses it. The service's
check also reports, after renewing the certificate and writing the trust
bundle, a trusted key that is unreadable (`pki: certificate authority key:
generation N key ca-N.key is unreadable: <cause>`, for example a key other
users can read) or does not match its certificate (`… does not match its
certificate: <cause>`), and a retired key or stray file it could not remove
(`pki: destroy retired keys: <cause>`). Neither stops the service: it starts,
or carries on, serving the renewed certificate and advancing a rotation as
usual, and logs, at start and on every check until the cause is gone:

```text
Failed to finish gateway certificate store cleanup err="<report>"
```

For a key report, fix the key file's owner and mode (owned by you, mode
`0600`); if the key is lost or is not the authority's, run `sproozi
certificates replace-ca`. For a removal report, remove the entry it names; it
is not a file Sproozi wrote in that form, such as a directory with a key's
name. A missing serving key is reported the same way (`… key ca-N.key is
missing; the next renewal will fail: recover it, or replace the CA`), so you
hear while the certificate is still valid. A trusted key that is broken
still fails the step that needs it: renewing from it, switching to it, or
retiring the authority before it, which would otherwise destroy the last key
that works. Each fails with `pki: serving CA key unavailable; recover it or
replace the CA: generation N key ca-N.key: <cause>`, where the cause is that
it cannot be read, `pki: one PKCS#8 private key required`, or `pki: private
key does not match certificate`. `sproozi certificates status` and `sproozi
doctor` do not show these reports yet; they appear only in the service log.

`pki/state.json` is read only up to 64 KiB. A rotation or `replace-ca` starts
only while the record leaves 1024 bytes below that, so a rotation it starts
can always finish or be undone. After several hundred generations one is
refused, before anything is written, with `pki: refusing to prepare: the
record is N bytes, and starting it needs 1024 bytes below the 65536 bytes
load reads` (or `replace`). The store then keeps working with its current
authority until that authority expires, renewing the certificate as usual,
but cannot rotate. A change of harnesses or inspected hosts that would grow
the record into those 1024 bytes is refused the same way, before a
certificate is issued (`pki: refusing to change the serving names: … the
serving names list does not fit`): the service keeps its current certificate,
which is not renewed until the names list shrinks again. The history cannot be shortened in
place, and no command starts a new local authority yet: `sproozi init`
refuses an installation whose authority state is missing. `replace-ca` on a
refused record also refuses, naming
the cause, when a stray `ca-N` file or a generation id in `state.json` would
number the new authority beyond that size: remove the stray file, or correct
or restore `state.json`, and run it again. An interrupted `replace-ca` on a
refused record, run again, ends with a valid store and every earlier key
destroyed, but numbered one higher than an uninterrupted run, keeping the
interrupted attempt's certificate as a retired generation.

These checks find damage and mistakes. They cannot authenticate the record:
whoever can write `pki/state.json` can write every file beside it, and the
directory's private permissions are what protect it. Two consequences of an
edit to `state.json` alone: from a replaced store (generation 1 retired, 2
serving), un-retiring generation 1 and recording a switched rotation from 1 to
2 loads, and the next check puts the retired authority's certificate back in
the trust bundle; and marking a generation retired makes the next check
destroy its key, without a retirement or the service's consumer check.

## Supported platforms

| Host | Engine | Automatic setup |
| --- | --- | --- |
| macOS | Docker Desktop, Linux containers | Verified |
| Linux | Docker Engine | Supported; no recorded acceptance run yet |
| Windows | Docker Desktop | Not supported; use the [manual configuration](../../cmd/sproozi/README.md) |

## Release images

A release CLI contains the digest of its native image, published as a
multi-architecture image (`linux/amd64`, `linux/arm64`). `sproozi version`
prints it. The release's `images.json` asset lists the image and platform
digests, the installed Codex and Claude Code versions, the helper contract and a
hash of the build recipe. `sproozi images status` shows the installed and
release images. Development builds have no release image; use `--image` or
`--build`.


## Build container images explicitly

Published images remain the default. Building is an administrator operation and
requires Docker with Buildx. The host does not need Go or npm: those tools run
in the image build stages. Base images and pinned dependencies still need
network access on the first build.

To build both the native agent image and the control image without setting up
an installation:

```sh
sproozi images build
```

The command builds from the first source it finds:

| Source | Used when |
| --- | --- |
| `--build DIR` | Given. A development checkout uses its own recipes and pins and may contain custom changes. |
| Installed release source | The CLI's package installed it in `PREFIX/share/sproozi`, beside `PREFIX/bin/sproozi`, and its `release.json` names the CLI version. The Homebrew formula installs it. |
| Release source bundle | Otherwise, for a released CLI. Downloads `sproozi_VERSION_source.tar.gz` and `checksums.txt` from the CLI's GitHub release, checks the archive against the checksum, builds in a temporary directory and removes it afterwards. The checksum comes from the same release, so it detects a damaged download, not a replaced release. |

A source-built CLI (`dev`) has no release source and needs `--build DIR`. Any
source with a `release.json` must match the released CLI version. The command
prints the source it uses on standard error.

This uses the same pinned Docker Bake recipe as release CI and loads the images
into the selected Docker engine as `sproozi-local/sproozi-native:VERSION` and
`sproozi-local/sproozi:VERSION`. `VERSION` is the CLI version, or `dev` for a
source-built CLI. Use `--image-prefix PREFIX` and `--image-tag TAG` to select
other names; use a distinct tag for modified source. `--platform linux/amd64`
or `--platform linux/arm64` selects one architecture; otherwise Buildx uses its
builder's default.

For a registry your Kubernetes nodes can access, authenticate with `docker login`
and explicitly publish:

```sh
sproozi images build \
  --image-prefix ghcr.io/YOUR-ACCOUNT --image-tag custom \
  --platform linux/amd64,linux/arm64 --push
```

The command uses your selected Docker context, Buildx builder and registry login.
Multiple platforms require `--push`. It reports the two image references; `--json`
returns `native`, `control` and `pushed`, with build progress on standard error.
A failed build returns an error and no success result. It never changes a running
installation and never builds automatically after a failed pull.

For local sessions, `sproozi init --build /path/to/sproozi` or
`sproozi images prepare --build /path/to/sproozi` builds and selects only the
native image. To use a native image built by `images build`, obtain its local
content ID with `docker image inspect --format '{{.Id}}' IMAGE` and pass that
`sha256:...` ID to `sproozi init --image`.

For Kind, load each locally built image with `kind load docker-image IMAGE
--name CLUSTER`. For other clusters, use `--push`, inspect the published images
with `docker buildx imagetools inspect IMAGE`, and configure the installation
with their digest-pinned references. Building does not deploy images or modify
cluster manifests. The control image supplies the controller, gateway, task
service and certificate controller; the native image supplies the managed
agents, checkpoint helper and network anchor.
