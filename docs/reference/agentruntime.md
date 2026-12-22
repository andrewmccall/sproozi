# AgentRuntime

`AgentRuntime` defines how the agent runs. An administrator sets container
images, resources, commands and security settings in `podTemplate.spec`. Images
must be pinned by digest.

The release's native image (`ghcr.io/andrewmccall/sproozi-native`) runs as
UID/GID 1000: it owns its home and workspace as 1000, managed sessions require
it, and the Docker network anchor admits only that user's traffic to the
gateway. Use `runAsUser: 1000` and `fsGroup: 1000` with it, for ordinary runs
too. Runtimes that mount the same [login store](#harness-sign-in) must use the
same user and group: Kubernetes applies each Pod's `fsGroup` to the claim when
it mounts, so a different group would take the login from the others. Sproozi's
own controller, gateway and certificate controller run as 65532; they share no
files with agents.

Ordinary runs use the configured command. For managed native sessions, the
controller sets fixed supervisor and checkpoint-helper commands. Resources and
security settings live in `podTemplate.spec`; there are no separate top-level
fields for them.

```yaml
spec:
  podTemplate:
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        fsGroup: 1000
        seccompProfile:
          type: RuntimeDefault
      containers:
      - name: agent
        image: registry.example/agent@sha256:<digest>
        resources:
          limits:
            cpu: "1"
            memory: 1Gi
            ephemeral-storage: 2Gi
        securityContext:
          runAsNonRoot: true
          readOnlyRootFilesystem: true
          allowPrivilegeEscalation: false
          capabilities:
            drop: ["ALL"]
          seccompProfile:
            type: RuntimeDefault
  workloadContainers: [agent]
  gatewayEndpoint: https://sproozi-gateway.sproozi-system.svc:8443
  clientConfig:
    trustBundleConfigMap:
      name: sproozi-sandbox-trust
      key: ca-bundle.pem
  ephemeralWorkspace:
    sizeLimit: 2Gi
```

Admission sums the actual limits across every container, including sidecars,
and compares the total with `AgentPolicy.spec.resourceBounds.max`. Each container
must declare a positive limit for every resource bounded by policy. The
workspace size is also checked against the ephemeral-storage bound.

The controller copies this template, binds the run identity, and injects the
contract, public trust material and one `sproozi-gateway` token into the selected
workload containers. Every capability uses that identity and HTTPS proxy
endpoint. Client-specific destination URLs belong in ordinary client settings.
No additional egress token or local proxy process is injected.

Workload containers get `OPENAI_API_KEY=sproozi-local-placeholder` only when
their harness's client reads its key from the Pod's environment: for
`harness: codex`, and for a runtime that names no harness, whose own launch
command Sproozi can't inspect. Other harnesses get no key variable from the
controller; their launch file or the runtime's command sets the placeholder
the client reads (see [model providers](harnesses.md#model-providers)). A
runtime with [`signIn`](#harness-sign-in) gets no key placeholder. See
[ADR 0071](../adr/0071-a-pod-gets-a-key-placeholder-only-for-a-client-that-reads-it.md).

`spec.gatewayEndpoint` names the gateway as an `https` URL whose host the
gateway's TLS certificate covers. Sandboxes resolve no names, so the controller
resolves that host itself when it creates each Pod and writes the address into
the Pod's hosts file. The host must therefore resolve from the controller, not
only from Pods. A lookup with no answer within one second is asked once more
with the resolver's own timeout, so a lost DNS reply delays the Pod, and every
other AgentRun the controller is reconciling, by about a second rather than the
resolver's five. While the host does not resolve, a run has no Pod and its
`Ready` condition is `False` with reason
[`SandboxNotCreated`](agentrun.md#ready-condition-reasons). Keep it a host name: managed harnesses also use it as the
authority of their control connection, which the gateway serves only by name.
The address is fixed for the Pod's life; a gateway Service recreated with a new
cluster IP reaches only new runs. See [ADR 0040](../adr/0040-sandboxes-reach-the-gateway-without-dns.md).

`AgentRun` cannot change the template, image, environment or security settings.
Containers share the Pod's network boundary; a helper that needs different permissions needs its own
workload. The managed checkpoint helper below receives no workload token and
has a separate private control volume.

## Container validation rules

Admission rejects a runtime unless every container, including helpers:

- drops `ALL` Linux capabilities and adds none;
- uses RuntimeDefault seccomp;
- disables privilege escalation;
- uses a read-only root filesystem.

Admission also rejects:

- init and ephemeral containers;
- shared process namespaces;
- `envFrom` and environment `valueFrom.secretKeyRef`;
- template volumes other than one `emptyDir` with a positive `sizeLimit`, one
  `configMap` or one `downwardAPI` source. Secret, projected-token, persistent,
  host and other sources are rejected.

A literal environment value or an explicit public ConfigMap key reference is
allowed. Keep credentials out of both. Only the controller adds the gateway
token and managed-session volumes.

If a custom runtime used a Secret mount or Secret environment reference, move
that credential into the gateway's configuration. Replace the mount with public
configuration or bounded scratch space. Don't paste the credential in as a
literal value.

## Runtime class

Optional `spec.runtimeClassName` sets the Pod's `RuntimeClass`, for example a
gVisor or Kata Containers class that your cluster provides. Empty uses the
cluster default. A class the cluster does not have fails the run with
`RuntimeInvalid`.

The trust ConfigMap must be in `sproozi-agents`, immutable and contain public CA
material only. Runtime, policy, template and run references resolve within the
run's namespace.

These rules, and for a managed run the [managed rules](#managed-native-sessions),
are checked when a run is admitted, not when the `AgentRuntime` is
created, and again just before the run's Pod is built. A runtime that breaks
any of them fails a queued run with reason `RuntimeInvalid` before it is admitted,
so it never counts against a concurrency cap, and fails an admitted run that
has no Pod yet when its Pod would be built. The API server can still refuse a
Pod that passes them, for example for a `hostPort` or an `Unconfined` seccomp
profile under the `restricted` Pod Security level of `sproozi-agents`, for a
negative `ephemeralWorkspace.sizeLimit`, for a `RuntimeClass` or
`PriorityClass` that does not exist, or because a LimitRange, admission policy
or webhook denies it. That refusal also fails the run with
`RuntimeInvalid`, with the API server's message, when the Pod is created;
until then the run is `Running` and counts against its caps. A create that fails
for a cause that may clear is retried instead, with reason
[`SandboxNotCreated`](agentrun.md#ready-condition-reasons). A run or session that already has
its Pod is not failed with `RuntimeInvalid` when its runtime is edited to break
a rule, or when the edit is reverted
([ADR 0077](../adr/0077-runtime-rules-gate-the-building-of-a-pod.md)). An edit
that also breaks the policy's resource bounds (a limit removed or raised, a
container added) still fails the run with `ResourceLimitExceeded`. To take
running work off a runtime, ask each session's owner to stop it, which keeps a
checkpoint, or set `spec.cancel: true` on its AgentRun. The `Ready` condition message names the runtime and the rule, for
example `AgentRuntime codex: cannot launch a sandbox: container "agent" image
must be digest pinned`. Fix the runtime. Then create a new ordinary run, or
start a managed session again from the session command that created it, such
as `resume`.

## Ordinary run completion

For the current adapter, use one workload container named `agent`. Validation
accepts other names, but completion reads only `agent` after the whole Pod
becomes terminal. Long-running ordinary sidecars prevent completion.

Run the CLI in one-shot mode and replace the shell with `exec`. The container's
actual exit code determines success or failure; review the proposed PR separately.
See [agent contract and completion](agent-contract.md).

The adapter creates ordinary disposable Pods. See
[dependencies](dependencies.md) for what a cluster needs.

## MCP client preparation

Optional `spec.clientConfig.harness` selects one of the [harness selectors](harnesses.md#harness-selectors)
native MCP configuration in the immutable contract. The administrator-owned
launch command loads only that configuration into disposable client state.
Only requested named MCP capabilities appear; credentials remain in the gateway.
The [harness reference](harnesses.md) describes formats, trusted launch examples,
model-provider setup and supported configurations.

## Harness sign-in

Optional `spec.clientConfig.signIn` gives the harness its own provider sign-in,
for a gateway that forwards it (`MODEL_AUTH_MODE=workload` with no key or
token for that provider; see
[ADR 0047](../adr/0047-harnesses-sign-in-to-their-own-model-providers.md)).

Set exactly one source:

| Field | Meaning |
| --- | --- |
| `secretName` | A Secret in `sproozi-agents` holding the sign-in. You create it from a credential the provider issued you, such as the output of `claude setup-token`. Its name must start with the runtime's namespace and a dot, such as `team-a.claude-sign-in`, so that no other namespace's runtime can mount it; otherwise the run fails with `RuntimeInvalid`. |
| `key` | Required with `secretName`. The controller mounts that key read-only at `/etc/sproozi/sign-in/<key>` in each workload container. For a managed session, name it after the harness's login file (`.credentials.json`, `auth.json` or `config.json`). |
| `env` | Optional, with `secretName` only. Also sets the sign-in as this environment variable, such as `CLAUDE_CODE_OAUTH_TOKEN`. Variables the controller sets itself, such as `SSL_CERT_FILE` or `HTTPS_PROXY`, are refused. |
| `claims` | Keep each named login in its own PersistentVolumeClaim, `<namespace>.sproozi-login-<harness>-<login>` in `sproozi-agents`, where `<namespace>` is the runtime's. The controller creates a missing claim before the Pod, labelled `sproozi.com/login=true` and `sproozi.com/login-namespace=<namespace>`, never deletes it, and mounts it read-write at `/etc/sproozi/sign-in`. A ResourceQuota or LimitRange that would refuse a new claim does not stop a login whose claim exists and has both labels. Needs `clientConfig.harness`. |
| `claims.storageClassName` | Optional. The claims' StorageClass; empty uses the cluster default. |
| `claims.accessMode` | Optional, default `ReadWriteOnce`. Sessions of one login on different nodes need `ReadWriteMany` and a StorageClass that supports it. |

In a managed session the supervisor copies the harness's login file
(`.credentials.json` for Claude Code, `auth.json` for Codex, `config.json` for
Copilot) from `/etc/sproozi/sign-in` into its native home before launch, then
keeps the two in step while the harness runs, syncing every second. A sign-in
or refresh in one session reaches the other sessions of that login within
about two seconds, and a sign-out within about four
([ADR 0049](../adr/0049-named-logins-share-a-live-store.md),
[ADR 0061](../adr/0061-a-stop-survives-an-interrupted-write.md)). The sync
copies only a whole login, in either direction: one that is not a JSON object
(after Copilot's comment header) stays where it is. Empty, missing and `{}`
mean "not signed in". For Copilot, whose `config.json` also holds its own
settings and folder trust, the sync copies only the members that hold its
sign-in, `authTokens`, `copilotTokens`, `lastLoggedInUser` and
`loggedInUsers`, each strings in objects and
arrays at most three deep; every other member stays in its session, which
trusts only its own workspace. A store an earlier release wrote with the
whole `config.json` gives sessions only those members, and the next sign-in,
refresh or sign-out rewrites it with them alone. A sign-out is shared only once two consecutive syncs
on each side have seen it, and from the harness's file only while the harness
runs: a login file
emptied or removed once a stop has begun leaves the store as it was. Nothing
from the file is shared once the harness has been killed. Each sync waits at
most five seconds for the store's lock, and a stop's save at most five
seconds in all; a stop whose save cannot finish in that time completes
anyway, leaves the store as it was and logs the missed save. A session that
starts while another holder keeps the lock fails to start after five
seconds; one whose volume itself stalls is not bounded.

The login file is bounded at 1 MiB. A store that is larger, is not a regular
file or links outside `/etc/sproozi/sign-in` does not fail a session's start:
the session starts without a sign-in and logs `Started the harness without a
sign-in: REASON` once. A store past the bound is emptied under its lock when
the supervisor can write it, so signing in again in any session of that
login restores it for all of them; a read-only store, such as a Secret, is
left as it is. The harness can write the store directly, so the bound does
not limit the storage it uses while its session runs (see
[security hardening](security-hardening.md#harness-sign-in-exposes-the-credential-to-the-agent)).

For Claude Code the store also holds `account.json`: the record of the
signed-in account, the `oauthAccount` member of its `.claude.json`. No other
member of that file leaves its session. The record passes only as numbers,
booleans, nulls and texts without spaces, and only with the login it was
learned with; a sign-out empties it. A store without it, as from an earlier
release, works, and gets it from the next session that has it. A Secret holds
one key, so each of its sessions learns its own record. A record that can't be
shared is logged once as `Skipped sharing account.json with the login's other
sessions: REASON` and doesn't stop the session.

A store that stops updating shows in the supervisor's standard error, which
is the agent container's output (`docker logs`, or `kubectl logs -c agent`):
`Stopped syncing the harness's sign-in with its login store: REASON` appears
once when syncing stops, again only if the reason changes, and `Resumed
syncing ...` when it recovers. Reasons include a login file that is not a
whole login, as from a client whose login format changed, and a store that
stayed locked by another session. Sessions of the login then ask to sign in
again, or keep a token another session has rotated. With no login
stored yet, sign in inside the session as you would on your own machine
(`/login`, or Codex's device-code sign-in). Sproozi never copies a login from
your machine, and the login never enters a checkpoint, so a session moved here
signs in once with this cluster's store of its login.

A session uses the login it was started with, `default` unless
`sproozi run --login NAME` named another; an AgentRun has no session and uses
`default`. Sessions of one login share its claim only within one namespace:
runtimes in different namespaces use different claims and sign in separately
([ADR 0084](../adr/0084-each-namespace-has-its-own-sign-ins.md)).

Claims made before each namespace had its own, named
`sproozi-login-<harness>-<login>`, are no longer mounted: the first session in
each namespace signs in again. List the old claims, and delete them once no
Pod uses them, with:

```sh
kubectl -n sproozi-agents get pvc -l 'sproozi.com/login=true,!sproozi.com/login-namespace'
kubectl -n sproozi-agents delete pvc -l 'sproozi.com/login=true,!sproozi.com/login-namespace'
```

A Secret named without its runtime's namespace fails that runtime's new runs
with `RuntimeInvalid`. Recreate it in `sproozi-agents` as `<namespace>.<name>`
and set `secretName` to the new name.

An AgentRun has no supervisor. For Claude Code, `claude-launch.py` (the stock
example's launch) does the same: it copies `.credentials.json` from the store
into the run's fresh native home before launch, keeps the two in step every
second under the store's lock, and saves the last change when Claude Code
exits, so a token refreshed in one run reaches the next. It follows the same
rules: a whole login only, a sign-out only once two syncs see it and never
from the save at exit, nothing once Claude Code was killed, and a store that
holds no whole login is never copied in. `--sign-in-wait SECONDS` (default 5)
bounds each wait for the store's lock. To sign in a new
Claude Code login once, start an AgentRun from a runtime with the same
`signIn.claims` whose container waits instead of launching, for example
`sleep 1800`, under a policy that grants `model.inference`. Then run
`kubectl exec -it -n sproozi-agents POD -c agent -- python3
/etc/sproozi/contract/claude-launch.py --login`, use `/login`, finish the
browser step on your own machine and exit. Claude Code's sign-in and refresh
reach the gateway's `platform.claude.com` route only in workload mode. A Secret stays as it is, so it suits a token that doesn't refresh,
and gives every session the same token. A client that keeps its own copy of a
refreshing token can still lose a refresh to another session of its login, as
on one machine. Give the claims a filesystem the agent user (UID 1000) can
write, for example through the Pod's `fsGroup`; the supervisor creates the
login file in an empty claim.

With `signIn`, workload containers don't receive the `OPENAI_API_KEY`
placeholder, even for Codex, because most clients would prefer it over their
own sign-in. A client
that needs a writable credential file, such as Codex's `auth.json`, copies the
mounted file into its home in the runtime's command. The gateway still
inspects and counts every model call, and refuses the forwarded credential on
any other inspected route. The agent can read its own sign-in.

```yaml
metadata:
  namespace: team-a
spec:
  clientConfig:
    harness: claude-code
    signIn:
      secretName: team-a.claude-sign-in
      key: token
      env: CLAUDE_CODE_OAUTH_TOKEN
```

For managed Codex, Claude Code or Copilot sessions that keep their own
named logins:

```yaml
spec:
  clientConfig:
    harness: codex
    signIn:
      claims: {}
```

## Model selection

Each AgentRuntime chooses its own model; there is no cluster-wide model
setting, and AgentPolicy budgets limit usage rather than naming a model. An
ordinary run's trusted launch command sets the model, for example
`codex exec --model` in the [SRE demo runtime](../../examples/sre-demo/agentruntime.yaml)
or the `SPROOZI_MODEL` environment variable in the
[stock harness examples](../../examples/harnesses/README.md). A managed native
session uses `clientConfig.nativeSession.model`, described below. A policy with
a positive `maxCostMicros` also needs a row for that exact model in the gateway's
[pricing table](required-secrets-and-config.md#model-pricing-format).

The examples use different models on purpose. The SRE demo pins `gpt-6.1-sol`
because its ChatGPT sign-in helper checks access to that exact model before
switching the demo to ChatGPT mode, with no fallback; see
[Model provider authentication](../guides/model-provider-auth.md). The other OpenAI examples use `gpt-5.3-codex` as a starting value,
and the Claude Code example uses `claude-sonnet-5-5`. The installed
pricing table has rows for all three. Replace any of them with a model your
provider account can use, and add a pricing row for it if a policy caps cost.

## Managed native sessions

Managed sessions require an explicit `clientConfig.harness` that names a
managed harness; [managed interactive sessions](harnesses.md#managed-interactive-sessions)
lists them. Selecting any other harness does not make it movable. The
repository's client images pin their releases in
[`hack/clients`](../../hack/clients/README.md). Sproozi checks supported native state and
completion records without requiring an exact client version. A move keeps the
same harness.

`clientConfig.nativeSession.model` selects the administrator's native model and
is bounded to 128 bytes without NUL or line breaks. Empty uses the stock default.
Codex also accepts `nativeSession.options`: at most 32 single-line
`key=TOMLvalue` entries, each at most 4096 bytes. Each key is read as a TOML
dotted key, as a user's `-c` arguments are: bare, double-quoted (TOML escapes)
or single-quoted parts, with spaces around them allowed; a key with an empty
part or a control character, or an entry with no value, is refused. However it
is spelled, a key cannot replace the approved instructions, the update gate
(`check_for_update_on_startup`), the whole `mcp_servers` table or its
`sproozi` control connection. Go string escapes that TOML lacks, such as
`\x41`, are refused; how the pinned Codex reads such a key was not
established. A `projects.*` option replaces the folder-trust entry Sproozi
writes for the workspace and can leave an unattended session waiting at
Codex's trust prompt.
Claude Code and Copilot reject Codex options. `nativeSession.signInToken: true`
says the gateway holds a sign-in token for the harness's provider rather than
an API key; only Copilot's launch changes, calling its plan's service with the
gateway's `copilot-sign-in-token` instead of OpenAI in bring-your-own-key mode.
Copilot with a key uses `gpt-6.1-sol` unless `model` names another. These
settings come from the approved current runtime, never a portable checkpoint.
For example:

```yaml
spec:
  clientConfig:
    harness: claude-code
    nativeSession:
      model: claude-sonnet-5-5
    trustBundleConfigMap:
      name: managed-native-trust
      key: ca-bundle.pem
```

This fragment supplements a complete managed runtime, which must have:

- exactly two containers, named `agent` and `checkpoint`, with
  `workloadContainers: [agent]`;
- a `checkpoint` container with no `env`, `envFrom`, `volumeMounts`,
  `volumeDevices`, `lifecycle` or `ports`;
- no template volume named `checkpoint-tmp`, which the controller reserves for
  the helper;
- non-root UID and GID 1000, read-only root filesystems and dropped capabilities;
- explicit resources and a bounded memory-backed workspace.

The first three are the managed shape. With `clientConfig.harness` naming the
session's harness, they are the managed rules. A managed run's admission checks
them with the [container validation rules](#container-validation-rules), so a
runtime that breaks one fails the run with `RuntimeInvalid` before it takes a
place under a cap, for example `AgentRuntime codex: cannot launch a sandbox:
checkpoint helper cannot receive credentials, mounts or workload hooks` or
`AgentRuntime codex: cannot launch a sandbox: managed runtime harness
"claude-code" does not match the session's harness "codex"`. The cluster
executor refuses such a start with the same reason before it creates a run
(see [placement outcomes](cluster-executors.md#placement-outcomes)). An ordinary
run on the same runtime is not checked against the managed rules. A managed
session that already has its Pod is not checked again, so it can still be
activated, attached to and stopped after such an edit, and one whose stop has
completed builds no Pod, so it ends `Succeeded` with `SessionStopped`.

The controller sets the supervisor and checkpoint-helper commands. The helper
mounts the workspace and a private temporary volume. It gets no provider
credentials, token mounts or harness environment. Pod completion alone
does not end a managed [visit](../../GLOSSARY.md#visit); Sproozi also checks
stop, usage and restore.

The managed template carries `sessions.sproozi.com/managed: "true"`. Each visit
gets fresh admission and gateway access. Trusted launch configuration supplies
the approved instructions on every visit. Codex keeps the instructions that a
conversation started with, so in a resumed session Sproozi has it add the
approved ones. Claude Code receives fresh
instructions, its tools and MCP connections, fixed completion hooks, permission mode and
settings; its transcript cannot grant any of them. Both harnesses rely on the
container and the enforced gateway network for isolation.

### Checkpoints

A checkpoint records the harness, its selected native state and the Git
workspace. Restoring one without starting an agent creates
`/workspace/session/workspace` and `/workspace/session/codex` or
`/workspace/session/claude`. It carries no gateway credentials, launch
configuration or personal native home.

Before Sproozi captures a checkpoint or starts the destination, the placement
must have:

1. the harness's acknowledgement that the turn and its tools finished;
2. revoked the visit's gateway access;
3. confirmed that the container stopped;
4. recorded finalized usage.

A native completion hint is not enough. If a Claude Code acknowledgement is
lost, a graceful move stays unavailable even when the container has stopped and
the transcript looks complete; `cancel` still works.

Supported native state covers foreground tools. Background tasks, subagents and
compaction are not supported. [ADR 0008](../adr/0008-selected-native-and-git-checkpoints.md)
and [ADR 0011](../adr/0011-native-session-compatibility-and-completion.md)
record the checkpoint format, legacy decoding and transcript edge cases.

See also the [profile setup](../../cmd/session-profile/README.md),
[supervisor contract](../../cmd/native-session/README.md),
[native launch and control](native-control.md) and
[checkpoint helper](../../cmd/checkpoint/README.md).
