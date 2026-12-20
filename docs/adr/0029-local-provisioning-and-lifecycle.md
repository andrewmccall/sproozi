# 0029: Local provisioning, per-harness placements and home-owned certificates

Status: accepted

Date: 2026-10-20

## Problem and constraints

The [simplified local onboarding proposal](../explanations/future-architecture/simplified-local-client-onboarding.md)
asks an installed CLI to prepare a usable local environment from a running
Docker engine. Before this change a user built three images, resolved Docker
content IDs, created a network, chose a host address, generated certificates
with OpenSSL and wrote the home configuration by hand.

The existing home already enforced the important boundaries: fixed image IDs,
a network anchor that permits one gateway socket, a gateway that holds provider
credentials, journals that reject changed placement configuration, and
selected-state checkpoints. Provisioning had to produce those inputs without
weakening them. The home also served exactly one harness: one placement, one
gateway listener, one provider credential and one inspection certificate.

## Decision

### Provisioning is a client-side journal, not a new service

`sproozi init --local` runs in the CLI. Each step records its result in
`installation.json` under one root lock, so a repeated or interrupted run
converges: Docker endpoint, image, owned network, probed gateway endpoint,
harnesses and credentials, certificate authority, configuration, service and
readiness. The output is the existing home configuration, which the home
service reads unchanged. Setup never overwrites an edited configuration. It
adds missing harnesses and refuses when placement-binding values differ.

The default root is `~/sproozi`. An existing platform configuration stays the
session commands' default, so manual installations keep working.

> Amended by [first-run fixes](#amendment-first-run-fixes): setup refuses a
> root it does not own. [ADR 0037](0037-one-command-surface.md) then made the
> default root `~/.sproozi` and removed the platform configuration default.

### The gateway address is measured, not assumed

Setup serves a nonce on a candidate host bind and fetches it from a container
on the installation's network. Candidates run from narrowest to widest:
loopback reached through the engine's host name, then the bridge gateway
address, then all interfaces. On Docker Desktop a live check showed the host
name forwards to host loopback, so the gateway binds only `127.0.0.1`. The home
accepts a loopback listener for this reason.

Readiness requires the real restricted path: a network anchor installs its
firewall, a worker joined to its namespace verifies the gateway's TLS identity,
then attempts forbidden paths. A probe without the anchor reaches those paths,
which shows the check discriminates. `sproozi-network probe` holds these checks,
and the image reports a helper contract version that setup requires.

### One local placement per harness

Each configured harness is a complete local stack: its own placement, grants
owner, gateway listener and provider credential. The stacks share the journal,
accounting ledger, images, network and certificate source. The first harness
keeps the original `local` placement and directories, so existing records stay
valid. `start --harness` chooses a stack per session. A move to any local
placement name resolves to the session's own harness.

A worker's anchor permits only its own placement's gateway port, so a Codex
worker cannot reach the Anthropic route or credential. Each gateway also
routes only its harness's model authority.

### The home owns its certificate authority

`internal/pki` creates ECDSA P-256 authorities and leaves with the operating
system's random source. Its store keeps CA generations, the trusted set, the
serving leaf and a rotation stage in one private directory. `state.json` is the
atomic commit point: new key and certificate files are written before the state
that names them. With `gateway.pkiDirectory`, the home daemon:

- renews the leaf after two thirds of its lifetime, checking every minute;
- serves it through an atomically replaced certificate, so new connections get
  the new leaf without a restart and existing connections keep theirs;
- records each allocation's trust generations before the bundle leaves the
  service, releases the record once usage is finalized or the placement independently recorded the stop, and
  switches or retires a rotation only when no recorded consumer lacks the new
  generation;
- never creates an authority at startup. Creation is a separate operation that
  refuses whenever any authority or leaf file exists, and setup runs it only
  before its journal records the certificate stage. A lost state file or key
  therefore stops issuance rather than producing an unrelated authority;
- checks its own listeners against the new trust after a switch, and retires
  the previous authority only when that check passes.

Emergency replacement is an explicit command that destroys every older key.

### Images come from the release, with explicit alternatives

One native image serves the worker, checkpoint-helper and anchor roles; the
placement fixes each role's command and privileges. A release builds it for
amd64 and arm64 on native runners from the existing pinned recipes, publishes it
by digest and embeds the digest in the CLI. Setup pulls that digest with a
private Docker configuration and records the content ID. `--image` accepts an
administrator override and `--build` runs the same recipes locally. Setup never
substitutes another source silently.

The published native image installs the client versions locked in
`hack/clients` at the release commit, and `images.json` records them. This
replaces [ADR 0024](0024-native-host-platforms-and-cli-releases.md)'s statement
that product versions do not pin agent clients, for that image only. Kubernetes
runtimes and the stock examples can still select other images, and the weekly
latest-client canary still tests newer releases.

### The home daemon is a detached process

`sproozi service start` runs `sproozi serve` in its own session with a private
log and PID file. Readiness is an answered control request; the gateway listens
before the control socket. Stopping the service refuses while sessions are
active unless the user explicitly leaves them running. Session commands start
an absent service for a provisioned installation.

Corrected 2026-12-05: the PID file no longer names the service. Each
`service start` wrote the PID of the copy it spawned, so two session
commands that both found the service stopped could leave it naming the copy
that exited because the other owned the state directory; `service stop` then
refused to stop the running service, or signalled whatever process reused
that PID. The service now names its own process in its answer to a session
listing on the owner-only control socket, which only the process that owns
the state directory's stores serves, and `service stop` signals that process
as soon as it answers. `service start` writes no PID file. The file is read
only for a running service of an earlier release, whose answer names no
process. A service started by hand with `sproozi service run` is now
stoppable too. Windows is unchanged: `service stop` cannot stop the service
there.

### Shared agent files are a launch-time snapshot

> Superseded by [ADR 0031](0031-user-profile-for-managed-sessions.md): the
> user profile replaces the `agents/` directory, keeps its ownership checks and
> Claude Code's `# User preferences` section, and also reaches Kubernetes.

The `agents/` directory holds the allowlisted shared agent files. The trusted home
reads them on every launch, rejecting links, special files, foreign or
writable-by-others files, oversized and non-UTF-8 text. The launch contract
delivers the text, separate from the approved developer instructions. Nothing
is mounted; the agent's edits are not written back; checkpoints still select
only the conversation and workspace. The user changes the files outside the
run, and each launch sees the current copy.

Codex receives the text as its user instruction file, `$CODEX_HOME/AGENTS.md`,
and its checkpoints still pass continuity validation. Claude Code, launched with
every settings source disabled, ignores its user memory file. Enabling the user
source loaded the file, but Claude then requested remote managed settings and
its graceful stop never completed. The supervisor therefore appends Claude's
text to the `--append-system-prompt` argument after the approved instructions,
under a `# User preferences` heading that says they never override them.

That gives Claude's preferences system-prompt position. It is accepted because,
in a local installation, the same user writes the approved instructions and the
shared files. Policy is enforced by the gateway and the restricted worker, not
by the prompt, so the ordering affects how well the model follows instructions,
not what it can reach.

## Alternatives

- **A long-running provisioning service.** It would centralise repair, but adds
  another owner and lock. The journal gives the same convergence from the CLI.
- **Assuming platform host addresses** such as `192.168.65.254`. It fails on
  engines with other addresses and cannot prove reachability. Measuring costs
  one container per candidate.
- **One placement serving both harnesses per launch.** It would change the
  placement fingerprint, invalidating retained records, and let one worker
  reach both providers' credentials through a merged route.
- **OpenSSL or a bundled PKI tool.** It adds a host dependency the proposal
  excludes. The Go standard library covers the needed certificates.
- **Time-based rotation overlap.** Simpler, but time alone does not prove a
  consumer has the new trust. Recorded consumers plus independent stop
  evidence do, and a stuck consumer blocks rotation visibly.
- **A writable bind mount of the shared agent files.** It matches the proposal's
  wording that agents may alter shared state. It needs a new mount contract in
  an exact-mount verifier, writes untrusted output onto the host, risks new
  transcript records that break capture, and widens configuration loading.
- **Enabling Claude's user settings source** so it reads `CLAUDE.md` natively.
  It loaded the file, but also enabled remote managed settings and broke
  graceful stops.
- **No shared instructions for Claude.** It keeps user text out of the system
  prompt, but leaves Claude users without a feature Codex users have, for no
  trust benefit.
- **Platform service managers (launchd, systemd user units).** They add boot
  persistence. They are deferred; the detached service meets the current
  requirement, and session commands restart it on demand.

## Tradeoffs and consequences

- Changing the image, network, gateway address or approved instructions of an
  installation with retained sessions is refused rather than migrated.
  Corrected 2026-12-19: see [changing the agent image](#amendment-changing-the-agent-image);
  the network and gateway address never change.
- Several local installations on one computer contend for the default port;
  the error names the port.
- Rotation can wait indefinitely for a consumer that never stops; `certificates
  status` names it. Cancelling the session releases it.
- Agents cannot change shared instructions.
- Claude's preferences share the system prompt with approved instructions, so
  the model may weigh them more than Codex weighs its user file.
- Docker Engine on Linux uses the bridge-address path, which has unit coverage
  but no recorded acceptance run.
- Automatic setup does not run on Windows hosts.
- Setup and `credentials add` restart the home daemon only when no session is
  active; otherwise they report that the restart is still needed.
  Corrected 2026-12-05: the command is `credentials set`; there is no
  `credentials add`.
- Not yet implemented: an `uninstall` or purge command (the guide gives manual
  removal), removing a stored credential (a harness's gateway requires its
  key), verifying a `--build` source against a release manifest, and probing
  host LAN addresses beyond the gateway's other ports. Each is a revisit
  condition below.

## Revisit conditions

- Users need agents to persist shared preferences or history: design a mount
  contract, concurrency rules and transcript validation for it.
- Claude Code offers user memory without enabling other settings sources:
  move Claude's preferences out of the system prompt.
- Shared agent files reach a placement whose approved instructions are written
  by someone other than the user.
- A supported platform needs boot persistence or a native service manager.
- Image upgrades must apply to installations with retained sessions: add a
  drained migration.
- A Linux or Windows acceptance run fails the endpoint or containment probes.
- Users need scripted uninstall, credential removal, verified source builds or
  LAN containment evidence.

## Amendment: first-run fixes

Added 2026-10-20, after five launch testers hit the same first-run problems.

> Partly superseded by [ADR 0037](0037-one-command-surface.md): `init --local`
> became `init`, the plain-`init` starter configuration and the platform
> configuration's precedence are gone, and the owner moved the default root to
> `~/.sproozi`, chosen by `--root` or `SPROOZI_ROOT`. Sproozi is unreleased, so
> no installation at `~/sproozi` is migrated. The root ownership check, the
> checkpoint defaults and the provider CA copy below still hold.

**Setup owns its root.** The guides once cloned the repository from the home
directory, which makes `~/sproozi` a Git checkout. Setup then failed the
private-directory check and suggested `chmod 700`; following it put
credentials, the CA keys and state into the checkout, one `git add -A` from a
commit, and the guide's `rm -rf ~/sproozi` removal would delete the checkout.
`init --local` now refuses a root that holds `.git` or any entry outside the
installation layout, names the cause and suggests `--root`. The default stays
`~/sproozi`: changing it would orphan existing installations and recorded
roots, and the check removes the collision without a migration. Revisit if
users still choose a checkout path after the guides change.

**One configuration wins predictably.** Plain `sproozi init` writes a starter
platform configuration, and the platform file used to win whenever it existed,
so a later `init --local` reported ready while session commands read the
starter and failed. A platform configuration now stays the default only while
it names a remote executor or is ready for `serve`; otherwise an existing local
installation wins. Discovery reads the file rather than moving it, so nothing
the user wrote is changed. Alternative rejected: having `init --local` rename
the starter, which mutates a file in another directory and still leaves the
rule implicit. Revisit if a partly written manual configuration is commonly
kept beside a local installation.

**The checkpoint default is 32 MiB, with 256 MiB retained.** The checkpoint
limit also bounds a workspace's expanded Git objects at `start`. At the
proposal's 8 MiB, ordinary repositories failed. 32 MiB covers repositories with
a few tens of MiB of history while leaving room to raise it to home's 64 MiB
ceiling, and 256 MiB of retained storage keeps eight maximum-size checkpoints
above the two-checkpoint minimum. Using the ceiling as the default was rejected:
it leaves no headroom and doubles the per-checkpoint memory home and the helper
hold. A remote executor must still use the same limit; the starter Kubernetes
examples use 8 MiB, so adding one needs matching values, which the
configuration check names. Existing installations keep their values. Revisit
when capture no longer holds checkpoints in memory or the 64 MiB ceiling moves.

Replaced 2026-12-19: the default is the ceiling, 64 MiB, with 512 MiB retained.
A checkpoint holds the conversation and the workspace in base64, so 32 MiB saved
about 24 MiB of both, and images and PDFs fill that in an ordinary session: an
8 MB PDF can take 22 MB of a Claude Code conversation. The helper now limits its
own memory use. With artifacts of 63 MiB, from all conversation to mostly
workspace, in all three harnesses, restore, check and capture peaked at 388 MB of
its 512 MiB. A conversation over the limit holds its stop until the limit is
raised (ADR 0083), which few people should have to do. Existing installations
keep their values. An executor may have a lower limit than home, so one at
32 MiB still works; a session too large for it is refused when it is sent
([ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md)).

**Provider CA bundles are copied into the installation.** Home applies one
owner-only check to every file it reads, so a world-readable
`--provider-ca-file` passed setup but stopped the daemon. Setup now validates
the bundle as PEM certificates and copies it to `credentials/PROVIDER-ca.pem`;
a later run with the flag replaces the copy and the configured path. The source
may be readable by anyone, since the bundle is public, but not writable by
every account, because whoever can change it can make the gateway trust another
endpoint with the provider key. Alternative rejected: relaxing home's check for
CA files, which adds a second file-trust rule to the daemon. The cost is that a
changed source takes effect only when setup copies it again.

**The model is optional.** Setup no longer asks for or requires a model, and
`serve` no longer lists it. Without one the harness uses its own default, as
the supervisor already omitted `--model` for an empty value; `--model` remains
an optional override. Pricing keys on the model each request names, not on
this setting, so cost accounting is unchanged.

## Amendment: changing the agent image

Added 2026-12-19. The refusal above tested for a placement settings file that
the service writes at its first start and never removes, so an installation that
had once run could never change its image, even with no session left. Setup also
recorded the new image before the configuration step refused it. `doctor` then
passed on the recorded image while sessions ran the earlier one.

**Sessions bind the image, not files.** A session binds it while its containers
run or may run it. A stopped one does not, wherever it ran: it resumes in the
image that this machine then has, as one from a cluster always did. Corrected
2026-12-20: one stopped on this machine used to bind, because that image's
client wrote its conversation, so the only way to a new image was to delete
such a session. An image from before 0.4.0 can't open what 0.4.0 saves, so that
rule would have left those sessions with no way on. The placement's records of visits that are not removed also bind, since
the service refuses changed settings while it has any.

**The change holds the state directory.** The CLI stops an idle service, takes
the service's own owner locks, checks the sessions again, and only then writes.
A service that read the configuration before the change reads it again once it
holds the directory, so none serves the earlier image.

**The journal is the intent.** The image goes to `installation.json` first and
`config.json` second, by one function that every command uses. Any difference
between them is repaired in that direction, which also covers installations an
earlier release left half changed. `doctor` fails on a difference.

**An upgraded CLI does not change the image by itself.** It prints one line when
a session starts; `images prepare`, or `init`, changes it. Alternatives
rejected: changing it at service start, which pulls gigabytes and changes agent
versions without being asked; and a notice on every command, which is noise in
scripts. An image chosen with `--image` or `--build` gets no notice.

A drained migration of retained sessions is still the revisit condition above.

## Links

- [Local sessions guide](../guides/local-sessions.md) and
  [local installation reference](../reference/local-installation.md)
- [Home configuration](../../cmd/sproozi/README.md)
- `internal/localsetup`, `internal/pki`, `internal/session/home`,
  `cmd/sproozi-network/probe.go`
- [ADR 0011](0011-native-session-compatibility-and-completion.md) for the
  native launch boundaries this keeps
- [ADR 0030](0030-kubernetes-release-assets-and-certificates.md) for the
  Kubernetes counterpart
