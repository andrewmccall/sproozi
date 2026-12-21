# Install on Kubernetes

This guide installs a Sproozi release on a Kubernetes cluster and runs a first
check that needs no model or GitHub account. You need kubectl and a cluster.
You don't need a checkout, a build or an image registry: the release's
manifests pull published images.

To build your own images instead, follow
[Install from a checkout](install-from-checkout.md).

Sproozi is a preview. Use an evaluation cluster first and read
[security hardening](../reference/security-hardening.md) before a longer-lived
deployment. [Core concepts](../explanations/core-concepts.md) explains runs,
runtimes, templates and policies.

## Before you start

You need Kubernetes 1.32 or later, kubectl 1.31 or later and a Linux cluster (Kind on macOS counts: its
nodes are Linux containers) whose network plugin
enforces NetworkPolicy from the moment a Pod starts, such as Calico or
Cilium. Kind's default network isn't enough: it lets a new Pod's first
traffic through before applying its policy.

## Download the release

Work in a new, empty directory. Set `VERSION` to the
[latest release](https://github.com/andrewmccall/sproozi/releases/latest),
then download the Kubernetes assets and check them:

```sh
VERSION=0.2.2
curl -fsSLO "https://github.com/andrewmccall/sproozi/releases/download/v$VERSION/sproozi_${VERSION}_kubernetes.tar.gz"
curl -fsSLO "https://github.com/andrewmccall/sproozi/releases/download/v$VERSION/checksums.txt"
grep "sproozi_${VERSION}_kubernetes.tar.gz" checksums.txt | shasum -a 256 -c -
tar -xzf "sproozi_${VERSION}_kubernetes.tar.gz"
```

The check prints `OK`. On Linux, `sha256sum -c -` works too. The archive
extracts to `sproozi-release/`.

## Create a Kind cluster

To try Sproozi on your computer, create a Kind cluster with Calico. Skip this
on a cluster you already have. Any cluster name works if `sproozi` is taken;
use the same name when you delete it.

```sh
kind create cluster --name sproozi --config sproozi-release/kind/cluster.yaml
kubectl apply -f https://raw.githubusercontent.com/projectcalico/calico/v3.30.4/manifests/calico.yaml
kubectl rollout status -n kube-system daemonset/calico-node --timeout=300s
```

The Calico manifest comes from Calico's own repository, not the release.

Kind selects the new cluster for kubectl. On any cluster, check that
kubectl points at the one you mean before installing:

```sh
kubectl config current-context
kubectl get nodes
```

## Install

The list below summarises what `sproozi-release/install/install.yaml`
creates; read the file itself if you need to audit it. It creates the
namespaces `sproozi-system` and `sproozi-agents`; the
controller and gateway Deployments in `sproozi-system`; and these cluster-wide permissions:

- The controller reads ConfigMaps, AgentPolicies, AgentRuntimes and
  AgentTemplates in every namespace, and updates and deletes AgentRuns in
  every namespace. It reads, creates and deletes sandbox Pods,
  ServiceAccounts and NetworkPolicies only in `sproozi-agents`. Nothing Sproozi installs creates
  AgentRuns; users and tools create them.
- The gateway reads Pods and their logs, events, ServiceAccounts, Services,
  Deployments, ReplicaSets and StatefulSets, and Sproozi's AgentRuns,
  AgentPolicies and AgentTemplates, in every namespace, and creates
  TokenReviews. An agent sees only what its policy allows through the gateway.
- Admin, editor and viewer ClusterRoles for Sproozi's resources, bound to
  no one until you bind them.

**This grants cluster-wide read of Pods, their logs and ServiceAccounts: use an
evaluation cluster.**

```sh
kubectl apply --server-side --field-manager=sproozi-installer -f sproozi-release/crds.yaml
kubectl wait --for=condition=Established --timeout=60s -f sproozi-release/crds.yaml
kubectl apply --server-side --field-manager=sproozi-installer -k sproozi-release/quickstart-self-managed-ca
kubectl rollout status -n sproozi-system deployment/sproozi-certificates --timeout=180s
kubectl rollout status -n sproozi-system deployment/sproozi-gateway --timeout=180s
kubectl rollout status -n sproozi-system deployment/sproozi-controller-manager --timeout=180s
```

The `quickstart-self-managed-ca` overlay applies `install/install.yaml` plus a
small certificate controller that creates the gateway's private CA. The gateway
usually restarts once or twice while it waits for its first certificate. Apply the
CRDs first, as above: if you apply the overlay before them, the controller and
gateway restart until the CRDs exist. The gateway allows only Kubernetes reads (`kubernetes.read`) until
you enable more.

To use certificates from your own issuer, such as cert-manager, apply
`sproozi-release/quickstart-external-ca` instead; see
[Gateway certificates](../reference/gateway-certificates.md#your-own-certificates)
for what to create first.

## Run the first check

The first check starts a sandbox Pod that lists Sproozi's Pods through the
gateway, tries three things its policy forbids, then waits 60 seconds so you can
inspect it.

```sh
kubectl apply -f sproozi-release/first-check/resources.yaml
kubectl create -f sproozi-release/first-check/agentrun.yaml
kubectl wait -n sproozi-agents pod -l sproozi.com/agentrun=first-check --for=create --timeout=180s
kubectl wait -n sproozi-agents pod -l sproozi.com/agentrun=first-check --for=condition=Ready --timeout=180s
kubectl logs -n sproozi-agents -l sproozi.com/agentrun=first-check -c agent -f
```

The log lists Sproozi's Pods, then prints:

```text
PERMITTED: Pod read succeeded
DENIED: Secret read is outside the policy
DENIED: direct API server path is blocked
DENIED: direct internet path is blocked
First check passed. Keeping this Pod for inspection for 60 seconds
```

The two network lines count a refused or timed-out connection as blocked. On a
cluster with no internet access at all, the internet line passes without
proving the policy works.

The run then becomes `Succeeded`, and shortly after Sproozi removes its Pod,
identity and NetworkPolicy:

```sh
kubectl wait agentrun/first-check -n sproozi-system --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s
kubectl get agentrun first-check -n sproozi-system
kubectl get sa,pods,networkpolicy -n sproozi-agents
```

The last command may list the run's ServiceAccount for up to half a minute;
run it again to see it gone. The `default` ServiceAccount and the
`sproozi-sandbox-default-deny` NetworkPolicy stay: they belong to the
namespace, not the run.

To run it again, delete the finished run first:
`kubectl delete agentrun first-check -n sproozi-system`.

## Next steps

- **Run a model.** The [investigation-to-PR demo](pr-demo.md) runs Codex
  against a broken workload and opens a pull request. It needs a model account
  and a GitHub App, and today it runs from a checkout.
- **Limit concurrent runs.** There is no cluster cap by default. Cap the runs
  one policy admits with `maxActiveRuns`; see
  [AgentPolicy](../reference/agentpolicy.md#concurrent-runs).
- **Keep certificates current.** The certificate controller renews the
  gateway's certificate itself. CA rotation is a manual, four-step process; see
  [Gateway certificates](../reference/gateway-certificates.md).
- **Reach a cluster executor from your machine.** The release doesn't install
  a cluster executor; [Run a task in a cluster](portable-workflows.md) sets one up
  from a checkout. `sproozi-release/cli-access/` then holds the CLI's
  ServiceAccount and Role, for the executor's namespace `sproozi-sessions`.
  Apply it and create the `sproozi` context; see
  [cluster executor access](../reference/cluster-executors.md).

## Troubleshooting

| Symptom | Next step |
| --- | --- |
| Nodes are `NotReady` and Pods stay `Pending` | The Kind config disables the default network; install Calico as in [Create a Kind cluster](#create-a-kind-cluster). |
| A Deployment has `ImagePullBackOff` | The nodes can't pull the release images. Check that they can reach `ghcr.io`, and that the node architecture is amd64 or arm64. |
| The gateway has `CrashLoopBackOff`, or its rollout times out | Read `kubectl logs -n sproozi-system deployment/sproozi-gateway --previous`; the message names the Secret, key and fix. |
| The gateway log starts with `WARNING: the gateway can <verb> ConfigMaps in sproozi-system, which hold its own configuration; remove the Role or binding that grants it (ADR 0045)` | A Role or ClusterRole bound to `sproozi-shared-gateway` lets it change its own configuration. Find the binding with `kubectl get rolebindings,clusterrolebindings -A -o wide \| grep sproozi-shared-gateway` and remove the rule or binding that grants that verb on ConfigMaps; the install grants none. The gateway checks once, at startup, so restart it afterwards to confirm the warning is gone. See [ADR 0045](../adr/0045-budget-ledgers-are-a-custom-resource.md). |
| `kubectl wait ... --for=create` says the flag is unknown | Use kubectl 1.31 or later. |
| The run stays `Queued` | Read its `Ready` condition. `WaitingForConcurrencyCap` means a concurrency cap is full. |
| The run is `Running` but has no Pod | Read its `Ready` condition with `kubectl describe agentrun first-check -n sproozi-system`. With reason `SandboxNotCreated` or `QuotaExceeded`, the message names the cause, such as a gateway host that does not resolve, and the controller retries; see the [AgentRun reasons](../reference/agentrun.md#ready-condition-reasons). |
| The run is `Failed` before a Pod appears | Run `kubectl describe agentrun first-check -n sproozi-system` and read the controller log: `kubectl logs -n sproozi-system deployment/sproozi-controller-manager`. |
| `AlreadyExists` when you create the run | Delete the earlier run first. |
| The run is `Failed` with `TemplateNotFound` | The run was created before `first-check/resources.yaml`. Apply that file, then delete the run and create it again. |
| `UNEXPECTED: direct API server path was reachable` or `direct internet path was reachable` | The network plugin doesn't enforce NetworkPolicy from Pod start. Use Calico or Cilium; see [security hardening](../reference/security-hardening.md). |

## Upgrade

Read the release notes' "Breaking changes" first. Before crossing a minor
version, delete finished AgentRuns and stop running ones while the old
controller still runs, and save your runtimes, policies and templates (see
[the alpha API](../contributing/releases.md#the-alpha-api)). Then apply the
new release's CRDs and overlay as in [Install](#install), and reapply
`cli-access/` if you use it. If the cluster has an
[executor](../reference/cluster-executors.md), update it after the gateway and
the controller, and update the agent image of its AgentRuntimes (the `image` of
the `agent` container, the release's native image or your build of it) after
the executor, not before: an executor before 0.4.0 can't stop a session in a
0.4.0 image. A 0.4.0 executor refuses to start or resume a session in an image
from before 0.4.0, and says so, until the image is updated.

`kubectl apply` does not delete objects a new release no longer ships. The
release notes' "Breaking changes" name any you must delete and how.

A new run that requests `github.pull_request` under a policy with no
repository, or `network.egress` from a template with no egress profile, now
fails at admission with `GitHubScopeInvalid` or `EgressScopeInvalid`. Before,
it was admitted and the gateway refused each of those requests. Runs already
active keep running; one still `Queued`, and a session resumed after the
upgrade, is checked as new. Fill the field the message names, or stop
requesting the capability.

Sandbox Pods that a controller from before the gateway token's directory
mount created keep the token they started with, and lose the gateway two hours
after they started. Upgrading leaves them running. List them:

```bash
kubectl get pods -n sproozi-agents -l sproozi.com/managed-by=sproozi-controller -o json \
  | jq -r '.items[] | select(any(.spec.containers[].volumeMounts[]?; .name == "gateway-token" and .subPath == "token")) | .metadata.name'
```

Stop and resume a session to give it a new Pod; an AgentRun whose command
reads the token once is bounded by the token either way. A run whose Pod the
old controller created but had not yet recorded when you upgraded stays where
it is, and the controller logs `existing sandbox ... has unsafe Pod settings:
containers` for it; cancel and resubmit the AgentRun, or stop and resume the
session. See
[security hardening](../reference/security-hardening.md#protect-transport-and-identities).

The workload container now mounts the directory `/var/run/sproozi/tokens/gateway`
rather than the file inside it. An AgentRuntime whose `podTemplate` mounts a
volume at that directory now makes every sandbox Pod invalid, because two
mounts share a path; move that mount elsewhere. A template mount at
`/var/run/sproozi/tokens/gateway/token`, which the API server refused before,
would now be accepted and hide the token.

## Uninstall

Delete the runs in every namespace first, while the controller is still
running: it removes each run's sandbox and then its `sproozi.com/agentrun-cleanup`
finalizer. A run left behind after the controller is gone keeps that
finalizer, and its namespace cannot be deleted until you remove it by hand.
Removing it leaves the run's sandbox objects in `sproozi-agents`: a controller
that starts again releases them, and deleting the overlay deletes that
namespace with them.

```bash
kubectl delete agentruns --all --all-namespaces --wait=true --timeout=5m
```

Deleting the overlay deletes Sproozi's namespaces and everything in them: the
certificate Secrets and CA key, the gateway's
[BudgetLedger](../reference/budgetledger.md) resources, and any AgentTemplates,
AgentPolicies and AgentRuntimes you created in `sproozi-system`, as the quickstart and examples
do. Export anything you want to keep before you delete it:

```bash
kubectl get agenttemplates,agentpolicies,agentruntimes -n sproozi-system -o yaml > sproozi-resources.yaml
```

```bash
kubectl delete -k sproozi-release/quickstart-self-managed-ca
```

If you installed the cluster executor example, delete its namespace too, after
its runs are gone:

```bash
kubectl delete namespace sproozi-sessions --ignore-not-found
```

The CRDs remain, with resources in namespaces you did not delete. To delete
those too:

```sh
kubectl delete -f sproozi-release/crds.yaml
```

If you created a Kind cluster for this guide, delete it instead:
`kind delete cluster --name sproozi`, with the name you created it with.
