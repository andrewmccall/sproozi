# 0049: Named logins share a live store

Status: accepted
Date: 2026-10-24

Extends [ADR 0047](0047-harnesses-sign-in-to-their-own-model-providers.md),
replacing how a harness's own sign-in is stored and reaches each session.

Superseded in part 2026-12-05: [ADR 0084](0084-each-namespace-has-its-own-sign-ins.md)
replaces the Kubernetes claim name and makes each namespace's logins its own:
a claim is `<namespace>.sproozi-login-<harness>-<login>`, and a sign-in
Secret's name starts with its runtime's namespace and a dot. Other decisions
in this record remain in effect.

Updated 2026-11-24: this record is the one place that decides how a login is
named, stored, shared, refreshed and saved. ADR 0047's section on where a
sign-in lives was removed, and the parts of it that still held moved here, each
with a dated line; ADR 0047 keeps whose credentials reach the provider and how
the gateway forwards them.

## Problem and constraints

ADR 0047 kept a harness's own sign-in outside its sessions: locally in one
file of a Docker volume, mounted at the login file's path; on Kubernetes in a
claim the supervisor copied into the session at launch and back at exit. Two
problems followed:

- On Kubernetes each session worked on a private copy. A refresh in one
  session didn't reach another, and the last to exit overwrote the store, so
  a session could be left holding a rotated, spent refresh token.
- Copilot replaces its `config.json` by rename, which a single-file mount
  refuses ([ADR 0048](0048-github-copilot-cli-is-a-managed-harness.md)), so
  the Docker mount couldn't serve it.

People also want more than one account per harness, such as work and personal.

Constraints: a login never enters a checkpoint, so a moved session signs in
again at its destination; Sproozi never copies a sign-in from the person's
machine; a read-only Secret holding a non-refreshing token keeps working;
whether a provider's terms allow a mechanism stays the person's choice.

## Decision

- **A login store is a directory** mounted at `/etc/sproozi/sign-in` on both
  backends: a Docker volume or a Kubernetes claim, holding the harness's login
  file.
- **The supervisor keeps the two copies in step while the harness runs.** It
  copies the store into the harness's home before launch, then every second
  compares both under an exclusive `flock` on the stored file. A change in the
  harness's file (a sign-in, refresh or sign-out) is written to the store in
  place; a change another session made to the store is written into the
  harness's file through a temporary file and rename. The harness's change
  wins when both changed, as the last write on one machine would. A final
  sync runs before the supervisor exits. Empty and missing both mean "not
  signed in". A store the supervisor can't write, such as a Secret, only flows
  in. A link may resolve only inside the sign-in directory, as a Secret's keys
  do, and the file is bounded at 1 MiB.
  Corrected 2026-11-16: the lock's wait and the final sync are bounded, and
  only a whole login, or a sign-out two syncs see while the harness runs,
  is copied either way; nothing from a killed harness
  ([ADR 0061](0061-a-stop-survives-an-interrupted-write.md)).
  Corrected 2026-12-05: for Copilot the store held the whole `config.json`,
  which also holds Copilot's settings and folder trust, so one session's
  harness could carry them into every later session of its login, which the
  "persist the whole harness home" alternative below rejects. Only the members
  the registry names as the sign-in (`SignInFields`: `authTokens`,
  `copilotTokens`, `lastLoggedInUser` and `loggedInUsers`; ADR 0048 gives
  their evidence), each strings in objects and
  arrays at most three deep, now pass either way; the rest of the file stays
  in its session. A store an earlier release wrote gives up only those
  members, and its next write drops the rest. Codex's and Claude Code's login
  files hold only their sign-in and still pass whole.
  Corrected 2026-12-05: the 1 MiB bound applied only to reading. The harness
  runs as the supervisor's user and can write the store directly, which is
  the one writable mount in a managed sandbox with no size limit (the
  claim's 16Mi request is not enforced by common storage classes), and a
  store past the bound failed every later session's start. Now a store that
  is not a bounded regular file starts the session without a sign-in, logged
  once, and one past the bound is emptied under its lock, as Claude Code's
  AgentRun launch helper also does; the next sign-in replaces it. This bounds
  the damage to one sign-in, not the storage a harness can use while its
  session runs ([security hardening](../reference/security-hardening.md#harness-sign-in-exposes-the-credential-to-the-agent)).
  Two other options were set aside. Mounting the store only in the helper
  container, so the helper is its only writer, would bound disk use, but it
  changes both runtimes' Pod and container shape, turns the supervisor's sync
  into requests across containers and needs its own record; it is deferred
  to the owner. A size-limited volume is not viable on Docker Desktop: a tmpfs
  volume loses the sign-in whenever Docker restarts, and the local driver has
  no size option on the virtual machine's ext4 disk.
  Corrected 2026-12-19: the login file alone is not a complete sign-in for
  Claude Code. It keeps the record of the signed-in account in its
  preferences, `oauthAccount` in `.claude.json`. Without that record it asks
  for the account's profile when it starts, and while the answer is missing it
  doesn't know its own `/remote-control` command
  ([ADR 0098](0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)).
  So the registry's `SignInItems` name what else a login store holds, beside
  the login file, which stays where it is:
  - Claude Code's record is a file of its own, `account.json`. Nothing else in
    `.claude.json` leaves its session. Only the record's flat members pass,
    either way: numbers, booleans, nulls and texts without spaces, at most 64
    of them, and only with a valid account ID.
  - The supervisor writes it under the login file's lock, with the digest of
    the login that it belongs to. A record with another digest is ignored. So
    a sign-in with another account, or by a session that doesn't know the
    record, never gets the old account's. A sign-out empties it.
  - A new session takes the record before its harness starts. A running one
    takes it only when it has none, or when another session replaced its login.
  - A bad or missing record is logged and left out. It never stops a login
    from being shared or a session from starting. A login stored by an
    earlier release works, and its record is added once a session has it. A
    read-only store only gives its record. On Docker the helper creates the
    file, because the store's directory is root's; with an older helper image
    the record stays in its session.
  - An item can also be a private directory in the store, which only its
    harness's adapter uses. Codex's `installations` holds its installation IDs
    ([ADR 0098](0098-remote-control-is-switched-on-per-session-and-served-by-the-gateway.md)).

  Two other options were set aside. One file for both would change the layout
  that earlier supervisors read. Sharing the whole home is still rejected, for
  the reason given in the alternatives below.
  Added 2026-12-19: the gateway serves Codex's request that revokes its sign-in,
  as `/logout` sends it. A sign-out therefore ends the login for every session
  that shares it, also where a session hasn't read the emptied store yet.
- **Logins have names.** `--login NAME` names one of a harness's logins;
  `default` is used when none is named. Names are per harness, at most 24
  lowercase letters, digits and hyphens, since they become volume and claim
  names. A session records its login, so `resume` and moves use the login of
  the same name at the destination.
- **Local:** one volume per installation, harness placement and login,
  `<network>-<placement>-login-<name>`. `sproozi init --harness H --sign-in
  --login NAME` records the login for the service; `sproozi run --login NAME`
  refuses a login that isn't set up, naming the ones that are, and refuses any
  login for a harness whose credential the gateway holds. `sproozi ls` shows a
  `LOGIN` column.
- **Kubernetes:** `clientConfig.signIn.claims` replaces `claimName`. Each
  login has the claim `sproozi-login-<harness>-<login>` in `sproozi-agents`.
  **The controller creates a missing claim** before the Pod, with the
  runtime's storage class and access mode, and never deletes it. A managed
  session mounts its registration's login; an AgentRun has no session and
  uses `default`.
  Superseded in part 2026-12-05 by [ADR 0084](0084-each-namespace-has-its-own-sign-ins.md):
  the claim is `<namespace>.sproozi-login-<harness>-<login>`, named for the
  runtime's namespace, so only sessions in one namespace share it; a claim
  under the old name is no longer mounted.
- **Gateway-held keys and tokens stay one per harness.** Naming them would
  need a credential and a gateway listener per name.

### How a login store is prepared and delivered

Moved 2026-11-24 from ADR 0047's "Where a harness's own sign-in lives",
unchanged but for its heading, one connecting sentence and the dated
corrections below.

- The helper image's `checkpoint init-login`, run as root
  with only `CAP_CHOWN` and no network, creates an empty mode-0600 file owned by
  uid 1000 and leaves the volume's directory with root, so later runs can
  inspect it.

  Corrected 2026-11-24: the directory stays with root at mode 0711 and the
  agent mounts it as the login store, not one file of it
  (`initLogin` in `cmd/checkpoint/login.go`, `EnsureLoginVolume` in
  `internal/runtime/docker/managed_engine.go`).
- A Secret holds a credential the person obtained through
  the provider's own flow, such as `claude setup-token`; the controller mounts it
  read-only at `/etc/sproozi/sign-in/<key>` and, with `env`, sets it as that
  variable.
  Superseded in part 2026-12-05 by [ADR 0084](0084-each-namespace-has-its-own-sign-ins.md):
  the Secret's name must start with the runtime's namespace and a dot.

## Evidence

- `cmd/native-session/signin_test.go`: two sessions sharing one store each
  survive a refresh by either (`r1`, `r2`, `r3` rotations); a third session
  starts with the current sign-in; a sign-out reaches the other session; two
  logins stay separate; a read-only store only flows in; a link out of the
  directory and an oversized file are refused; stop saves the last change once.
- `internal/runtime/docker/login_test.go`, `internal/session/home/login_test.go`,
  `internal/session/coordinator_test.go`, `internal/localsetup` and
  `internal/runtime/kubernetes` tests: per-login volumes and claims, a move
  keeping its login, refusals naming existing logins, claim creation once.
- Claude Code 2.1.302: a linked `.credentials.json` is replaced by a regular
  file on refresh, so a link into a volume loses every refresh; a mounted
  file is written in place; an empty file reads as "Not logged in"; and every
  refresh returns a new refresh token. (Moved 2026-11-24 from ADR 0047's
  Evidence, unchanged.)
- Claude Code 2.1.348, 2026-12-19: a sign-in clears the old record, writes
  the login, and writes the new record about 3 ms later, so the supervisor
  reads the login first and checks it again after the record. With a stored
  login and record, and a profile request that is never answered, remote
  control connects; with the login alone it doesn't
  (`TestStockClaudeRemoteControlWithAStoredLogin`).
- `cmd/native-session/signin_items_test.go`: the record across sessions, a
  refresh, another account, a sign-out, an older supervisor, a read-only store
  and records that a session spoiled.
- Not yet verified: that stock Codex, Claude Code and Copilot re-read their
  login file when another process changes it, rather than keeping the token
  they loaded. A client that keeps its own copy can still fail a refresh after
  another session rotated the refresh token, as it would on one machine.

## Alternatives

- **Keep copy-in and write-back at exit.** Simplest, but sessions diverge and
  the last to exit wins.
- **Mount the login file directly**, as Docker did. Copilot can't use it, and
  on Kubernetes the session folder is restored after the Pod starts, so a
  mount there would break the restore's ownership checks.
- **Link the login file into the store.** Claude Code replaces the link with a
  regular file on refresh (see Evidence), and Copilot replaces its file too, so
  the store would miss every refresh.
- **Import the person's existing logins.** Rejected: Sproozi never copies a
  sign-in from the person's machine, and each placement signs in fresh.
- **The remote executor creates claims.** The controller already writes the
  sandbox objects in `sproozi-agents` (ADR 0092) and creates the Pod that
  needs the claim; the executor would need new rights there.
- **Persist the whole harness home.** Simpler mounts, but it carries hooks,
  settings and instructions from one session into the next. (Moved
  2026-11-24 from ADR 0047's alternatives, unchanged.)
- **The first Kubernetes run writes its login into a ConfigMap.** Sandboxes
  have no Kubernetes credentials, by design, and ConfigMaps aren't for
  secrets. (Moved 2026-11-24 from ADR 0047's alternatives, unchanged.)
- **Name gateway-held keys too.** Not needed for several accounts of a harness
  that signs in itself; revisit if people need several keys per harness.

## Consequences and limits

- A sign-in reaches the other sessions of its login within about a second.
  Corrected 2026-11-16: within about two seconds, and a sign-out within
  about four ([ADR 0061](0061-a-stop-survives-an-interrupted-write.md)).
- Sessions of one login on different Kubernetes nodes need a storage class
  that supports `ReadWriteMany`; the default `ReadWriteOnce` shares a claim
  only on one node.
- Deleting a login's volume or claim signs that login out everywhere.
- Docker no longer needs Engine 26 for `volume-subpath`.

Revisit if a client keeps its own copy of a refreshing token and loses it to
another session, if a provider offers per-session tokens, or if people need
several gateway-held keys per harness.

## Implementation

[sync](../../cmd/native-session/signin.go),
[account record](../../cmd/native-session/signin_items.go),
[login names](../../internal/harness/login.go),
[Docker volume](../../internal/runtime/docker/placement.go),
[Docker login volume and helper](../../internal/runtime/docker/managed_engine.go),
[login file preparation](../../cmd/checkpoint/login.go),
[Kubernetes claims](../../internal/runtime/kubernetes/sandbox.go),
[service](../../internal/session/home/service.go),
[local setup](../../internal/localsetup/install.go),
[AgentRuntime reference](../reference/agentruntime.md#harness-sign-in),
[local sessions](../guides/local-sessions.md).
