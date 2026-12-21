# Hermes with cluster work

This deployment connects the stock Hermes persistent assistant to the cluster
work endpoint of a [cluster executor](../../GLOSSARY.md#cluster-executor) at
`/work/mcp`. Each Codex [cluster work](../../GLOSSARY.md#cluster-work) session runs
in `sproozi-agents`; its conversation, supported Git workspace and bounded final
answer survive the Pod. The developer can claim that stopped session and
continue it in local Docker. Hermes can also delegate to a
[Claude Code executor](portable-workflows.md#start-a-session-on-the-cluster-and-attach-from-anywhere)
with `"harness": "claude-code"`; each executor runs one harness.
[Run a persistent Hermes assistant on Kubernetes](hermes-orchestration.md)
covers the separate [task service](../../GLOSSARY.md#task-service), which
retains answers but not the conversation or workspace.

The cluster steps use a checkout of this repository. Claiming and resuming the
work locally uses the `sproozi` CLI; see
[Install the CLI](install.md). Build the native image from a
checkout at the same release as the CLI, for the reason given in
[Move a live session between Docker and Kubernetes](session-mobility.md#prepare-the-administrator-owned-setup).

## Existing-cluster deployment

Follow [Install from a checkout](install-from-checkout.md),
including enforcing CNI, shared gateway TLS/provider credentials and the
immutable sandbox trust bundle.
[Cluster dependencies](../reference/dependencies.md) lists what else the cluster needs.

Build and publish the [native image](../../internal/runtime/docker/image/Dockerfile)
with the approved Codex/Claude Code clients, supervisor, checkpoint
helper and profile executable. Select its immutable registry digest. It must be
available on every execution node. The cluster executor uses this image because it also
needs Git to prepare workspace inputs; the smaller controller image does not
contain `session-profile` or Git.

The [complete Kubernetes example](../../examples/portable-workflows/kubernetes/kustomization.yaml)
contains a managed Codex runtime, policy/template, dedicated cluster executor
ServiceAccount, namespace-scoped roles, persistent cluster executor storage,
private TLS Service and the
persistent Hermes Deployment. You need a default StorageClass or explicit PVC
`storageClassName` values. Use quota-enforced cluster executor storage: Git
revision restoration stages retained objects on that PVC under the profile
service container's
resource limits. It selects the same Hermes persistent assistant names as the
older example; choose the intended MCP configuration before installation.

Render and review a private copy:

```sh
umask 077
mkdir -p .local/retained-work
chmod 700 .local/retained-work
make kustomize
bin/kustomize build examples/portable-workflows/kubernetes \
  > .local/retained-work/stack.yaml
```

Replace every `REPLACE_WITH_REVIEWED_DIGEST` image, review the model, runtime
resources and policy ceilings, and select an immutable certificate-only trust
ConfigMap named `portable-codex-trust` in `sproozi-agents`. Create it from the
installed gateway's public CA bundle with `immutable: true`, using the same
procedure as the install guide. Its CA must verify the gateway certificate.
Use the same harness and instruction bytes as the home configuration.
The example's model-only policy deliberately needs additional reviewed grants
before accessing GitHub or Kubernetes.

For Sproozi development, follow "Enable retained cluster tasks" in
[Run a task in a cluster, then resume it locally](portable-workflows.md#enable-retained-cluster-tasks)
to configure the gateway's App installation and approved repository/base scope.
Add `github.pull_request` to the example policy's `allowedCapabilities`, a finite
budget under `budgets.github.pull_request`, and the intended repository/base
branch under `githubPullRequest`. The profile's allowance must fit that budget.
Extend the gateway inspection certificate for `github.com` and `api.github.com`.
For compilation, use the guide's offline Go image and its larger memory/workspace
limits. The small default runtime is suitable for short investigation sessions.

## Profile configuration and credentials

Issue a cluster executor TLS certificate for `sproozi-work.sproozi-sessions.svc`.
Use your internal PKI or the test-CA procedure in the Hermes guide with this
service hostname. Save the chain and private key as
`.local/retained-work/owner.crt` and `owner.key`, and the issuing CA as
`owner-ca.crt`, mode `0600`. Generate the Hermes work token, and save the
persistent assistant's separate model credential directly to `model-key` using your
secret tooling:

```sh
openssl rand -hex 32 > .local/retained-work/work-token
openssl rand -hex 32 > .local/retained-work/api-key
```

Save this configuration as `.local/retained-work/profile.json`. Replace the
instruction digest with SHA256 of the exact template instruction bytes. Review
the approved repository/ref, principal, duration, byte limit and allowances:

```json
{
  "harness": "codex",
  "listen": "0.0.0.0:8443",
  "certificateFile": "/var/run/sproozi-work/tls.crt",
  "keyFile": "/var/run/sproozi-work/tls.key",
  "workTokenFile": "/var/run/sproozi-work/work-token",
  "principal": "developer",
  "placementName": "engineering",
  "namespace": "sproozi-sessions",
  "templateName": "portable-codex",
  "directory": "/state/profile",
  "instructionDigest": "REPLACE_WITH_64_LOWERCASE_HEX",
  "allowances": {
    "model.inference": {
      "units": {"bounded": true, "value": 200000},
      "costMicros": {"bounded": false, "value": 0}
    },
    "github.pull_request": {
      "units": {"bounded": true, "value": 30},
      "costMicros": {"bounded": false, "value": 0}
    }
  },
  "maxDuration": "30m",
  "workTokenMaxDuration": "30m",
  "maxCheckpointBytes": 33554432,
  "retainedBytes": 2147483648,
  "repositories": {
    "sproozi": {"url": "https://github.com/andrewmccall/sproozi", "ref": "main"}
  }
}
```

A session larger than `local.maxCheckpointBytes` in a developer's `config.json`
runs in the cluster but can't be pulled until they raise it. That value is 64
MiB for a new `sproozi init` installation, 32 MiB for one created before 0.4.0.
Clients before 0.4.0 need the two to be equal, so keep 32 MiB here until
everyone has upgraded. A session larger than the executor's limit is refused
when it is sent, and stays on the developer's machine. The checkpoint container
needs 512 MiB of memory for limits above 32 MiB. An executor that runs remote work
accepts at most 64 MiB here; one without it accepts up to 256 MiB
([reference](../reference/cluster-executors.md#what-the-executor-publishes)).

`workTokenMaxDuration`, required with `workTokenFile`, caps each task Hermes
submits with the work token: a task without a `maxDuration` gets it, and a
longer one or `none` is refused. `maxDuration`, optional, caps every launch,
yours included, and `workTokenMaxDuration` must fit within it. Omit
`maxDuration` to let work you submit yourself run without a deadline; see
[ADR 0056](../adr/0056-whoever-starts-work-sets-its-deadline.md) and
[ADR 0057](../adr/0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md).

`retainedBytes`, optional, bounds what cluster work keeps on the executor's
volume, at least twice `maxCheckpointBytes`; it defaults to 1 GiB, or twice
`maxCheckpointBytes` when that is larger. Keep it below the volume's size. A
task is refused with `retention_full` while what is kept, plus what each
unfinished session and the new one may still keep, would exceed it, and with
`sessions_full` at 1024 sessions. Make room with `sproozi rm ID --cluster`
([retention](../reference/cluster-executors.md#retention)).

Apply namespaces from the installation before creating these objects. The
cluster executor, its profile and credentials, and its managed runs live in
`sproozi-sessions`, apart from the gateway's configuration in `sproozi-system`:

```sh
kubectl create namespace sproozi-sessions --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace sproozi-coordinators --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic sproozi-work-credentials -n sproozi-sessions \
  --from-file=tls.crt=.local/retained-work/owner.crt \
  --from-file=tls.key=.local/retained-work/owner.key \
  --from-file=work-token=.local/retained-work/work-token \
  --dry-run=client -o yaml | kubectl apply -f -
{ kubectl create configmap sproozi-work-profile -n sproozi-sessions \
    --from-file=profile.json=.local/retained-work/profile.json --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -
{ kubectl create configmap sproozi-remote-executor -n sproozi-sessions \
    --from-file=ca.crt=.local/retained-work/owner-ca.crt --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -
kubectl create secret generic hermes-coordinator -n sproozi-coordinators \
  --from-file=model-key=.local/retained-work/model-key \
  --from-file=task-token=.local/retained-work/work-token \
  --from-file=api-key=.local/retained-work/api-key \
  --dry-run=client -o yaml | kubectl apply -f -
```

The executor's profile and CA ConfigMaps are immutable, so the executor cannot
rewrite them. To change one, delete it, create it again the same way and
restart the executor.

Combine Hermes's normal public roots with the cluster executor's public CA as
`ca-bundle.pem`, following the Hermes guide's `docker run --entrypoint /bin/cat`
procedure. Create `hermes-task-trust` in `sproozi-coordinators` from that bundle.
Hermes receives only the work token. Your CLI and service sign in as the
`sproozi-cli` ServiceAccount, which additionally authorizes exclusive
export/claim. The persistent assistant
manifest, shared with the [task service](hermes-orchestration.md), reads its
bearer token from the `hermes-coordinator` key `task-token`, so that key holds
the work token here.

```sh
kubectl create configmap hermes-task-trust -n sproozi-coordinators \
  --from-file=ca-bundle.pem=.local/retained-work/ca-bundle.pem \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f .local/retained-work/stack.yaml
kubectl -n sproozi-sessions rollout status deployment/sproozi-work --timeout=180s
kubectl -n sproozi-coordinators rollout status deployment/hermes-coordinator --timeout=180s
```

Keep one cluster executor replica and its PVC. The Deployment uses the Recreate
strategy. A process lock also prevents two cluster executors from using the same
directory. The cluster executor requires Pod exec/patch/delete in the isolated `sproozi-agents` namespace to
drive fixed native lifecycle operations. It is trusted control-plane software;
sandboxes and Hermes receive no such grants. Kubernetes RBAC does not limit this role to
dynamically created Pod names.

## Trigger, inspect, retrieve and resume

Forward Hermes's private native API as described in the Hermes guide. Generate a
saved JSON request containing a new UUID and the exact native-work fields:

```json
{
  "requestId": "REPLACE_WITH_A_NEW_UUID",
  "repository": "sproozi",
  "harness": "codex",
  "executor": "engineering",
  "task": "Investigate the specified Sproozi defect, propose the smallest fix, run the available checks, and report the changed files and limitations."
}
```

To delegate Claude Code tasks too, apply the
[Claude Code executor example](../../examples/portable-workflows/kubernetes/claude/kustomization.yaml),
which admits Hermes on port 8443, give it its own work token, and add a second
entry under `mcp_servers` in Hermes's configuration with
`url: https://sproozi-work.sproozi-claude-sessions.svc:8443/work/mcp` and that
token. Its submissions name `"harness": "claude-code"` and its executor's
`placementName`; the result is Claude's final reply.

Ask Hermes to call `sproozi_run` with that exact object, then call
`sproozi_status` for the returned `id` until the cluster executor reports `retained` or an
actionable failure. Reuse the complete saved submission after an uncertain reply.
`sproozi_sessions` returns an object with a `sessions` array. Task text and results
remain untrusted. Requests cannot select images, templates, credentials or policy.

To follow the work from your own machine, apply `cli-access` in
`sproozi-sessions` and create the `sproozi` context, as
[cluster executor access](../reference/cluster-executors.md) shows. The example
Service already carries the `sproozi.com/remote-executor` label. Use the same
approved native instructions and byte limits locally.
[Run a task in a cluster, then resume it locally](portable-workflows.md) has the
complete command sequence:

```sh
sproozi sessions --cluster
sproozi status ID --cluster
sproozi pull ID
sproozi resume ID
sproozi stop ID
```

You can claim a checkpoint only after the task completes, the sandbox stops and
usage accounting finishes. Local resume starts a new execution with current
local permissions. Saved history grants no access. The agent resumes its native
conversation. Cross-harness handoff is a separate deferred feature.

## Failures and cleanup

| Observation | Next step |
| --- | --- |
| Hermes cannot discover tools | Inspect its native logs and the cluster executor's TLS, CA and work token. All MCP output schemas must have object roots. |
| Cluster executor is unready | Inspect its logs, PVC permissions, mounted config/credentials and namespace-scoped RBAC. |
| Cluster phase is `unknown-stop` or `unknown-usage` | The executor retries by itself. Preserve the session/operation UUID and journals. Inspect the Pod and cluster executor logs, then use `recover` to retry at once; do not manufacture a new submission. |
| Cluster phase stays `active` | The task's turn is still running; the executor waits for it to complete. `cancel` stops it now instead. |
| Cluster phase is `preparing` with a problem | Preparation failed, for example a denied policy. Fix the cause, then `recover`. |
| Native state is missing or incompatible | Retain the source evidence. Use the same harness and matching instructions. Check whether its saved state is supported. |
| A deadline or cancellation stops work | Inspect status. A task stopped at its deadline, or any cancelled work, has nothing to resume. An interactive session stopped at its deadline keeps its files and conversation; `resume` continues them. Unknown stop or accounting prevents export. |
| Home storage is full | Resolve capacity before pull/resume. A failed capacity check does not transfer ownership or start another writer. |

Use `sproozi cancel ID --cluster` for cluster cancellation.
Inspect running Pods with the administrator kubeconfig and application logs with
`kubectl logs -n sproozi-sessions deployment/sproozi-work`. Retained final output is
available through status after Pod deletion; full live Pod logs have Kubernetes'
ordinary log lifetime. Cluster executor and Hermes logs are separate from native checkpoints.

Stop or cancel active sessions before removing the deployment. Back up cluster executor
and Hermes PVCs if their sessions must survive. Deleting the rendered stack also
deletes those PVCs. AgentRuns, the controller installation and gateway credentials
have separate lifecycles. For a local trial, delete only the dedicated Kind cluster you created.
