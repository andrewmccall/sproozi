# 0092: The controller reaches sandbox objects only in sproozi-agents

Status: accepted
Date: 2026-12-05

Replaces [ADR 0023](README.md#removed), which kept the controller's sandbox
writes in `sproozi-agents` but granted their reads in every namespace.

Amended 2026-12-19: the Role also grants `get` on PersistentVolumeClaims in
`sproozi-agents`, and no other new verb. The controller creates a login's claim
again for every run, and admission answers before the API server sees that the
claim exists, so a used-up quota or a LimitRange blocked every later run of
that login. When the create fails, the controller now reads that one claim by
name, uncached, and uses it if it carries the login's labels and is not being
deleted. Reading before every create was not chosen: it would need the same
permission and add a request to every run. Where the Role is not yet updated,
the read is refused and the run reports the create's refusal, as before.

## Problem and constraints

The controller parses untrusted input: AgentRun specs and sandbox termination
messages. A flaw there acts with its RBAC, so its grants should be what its
code calls and nothing more.

ADR 0023 moved the controller's sandbox writes into `sproozi-agents` and kept
`get`, `list` and `watch` on Pods, ServiceAccounts and NetworkPolicies in
every namespace, because the Pod watch and the cached ServiceAccount and
NetworkPolicy reads start informers, and an unscoped informer lists the whole
cluster. The manager's cache was unscoped, so the controller held every Pod in
the cluster in memory, and its token could read every Pod spec. Every Pod,
ServiceAccount and NetworkPolicy the controller reads is in `sproozi-agents`.

The leader-election Role, from the Kubebuilder scaffold, also granted every
ConfigMap verb in `sproozi-system`. Leader election uses a Lease
(controller-runtime's default lock), and that namespace holds the gateway's
egress profiles, MCP registry and model pricing, which ADR 0045 keeps away
from every other writer.

## Decision

- **The informers are scoped.** `cmd/main.go` sets `cache.Options.ByObject`
  for Pods, ServiceAccounts and NetworkPolicies to `sproozi-agents` only.
  AgentRuns, AgentTemplates, AgentPolicies and AgentRuntimes stay cached in
  every namespace, and ConfigMaps stay uncached.
- **The reads move with them.** The Role `controller-sandbox-writer` in
  `sproozi-agents` (`config/agent-rbac`) grants `get`, `list` and `watch` on
  Pods, ServiceAccounts and NetworkPolicies beside the writes ADR 0023 put
  there: create and delete on Pods and ServiceAccounts, create, update and
  delete on NetworkPolicies, get, create and delete on contract ConfigMaps,
  and get and create on login claims (ADR 0049; get since 2026-12-19).
- **The cluster-wide role keeps Sproozi's own resources and one read.**
  `controller-manager-role` grants `get`, `list`, `watch`, `update` and
  `delete` on AgentRuns, `update` on their status, `get`, `list` and `watch`
  on templates, policies and runtimes, and `get` on ConfigMaps, for a managed
  run's registration and profile archive in its own namespace. The unused
  `patch`, status `get` and `agentruns/finalizers` grants are gone: the
  controller issues no patches and sets no owner references.
- **Leader election holds a Lease and events only.** The leader-election Role
  in `sproozi-system` grants `get`, `create` and `update` on Leases and
  `create` and `patch` on events, and nothing on ConfigMaps.
- **Markers generate the namespaced Role.** `+kubebuilder:rbac` markers with
  `namespace=sproozi-agents` now record the sandbox rules, so the generated
  `config/rbac/role.yaml` holds a ClusterRole and a Role. It is still not
  installed; `test/manifests` checks that the installed roles cover it.
- **A test holds the grants exact.** `test/manifests` resolves every rule
  bound to the controller's ServiceAccount in the release install and fails on
  any grant beyond a table of what a code path needs, naming the grant, and on
  any need not granted. It also fails if any installed identity, the
  controller included, can write ConfigMaps in `sproozi-system`.

## Why ADR 0023's choice no longer holds

ADR 0023 took cluster-wide reads as a constraint of the informers. They were a
constraint of the unscoped cache, which one option removes. It rejected
generating the namespaced Role from markers because the default kustomization
would move it into `sproozi-system`; the generated file is not installed, so a
marker can record the rule without placing it.

## Alternatives

- **Keep the cluster-wide reads.** No startup risk, but the controller lists
  and caches every Pod in the cluster within a 128Mi limit, and its token
  reads every Pod spec.
- **Read sandbox objects uncached.** Only `get` would be needed, but every
  reconcile would read the API server for each object, and the Pod watch that
  wakes a run when its Pod ends would still need `list` and `watch`.
- **Scope the whole cache to `sproozi-agents`.** AgentRuns, templates,
  policies and runtimes live in run namespaces, so the controller could not
  serve them.

## Tradeoffs and consequences

A Role or cache scope that disagree fail at runtime, not in a unit test: an
informer the RBAC does not allow never syncs, so the Pod watch stops the
manager after its cache-sync timeout, and a cached ServiceAccount or
NetworkPolicy read blocks its reconcile. A unit test in `cmd` pins the cache
scope, and `test/manifests` pins the Role, but only `make test-e2e`, which
installs the release with its RBAC and runs a run to completion, proves they
agree: the Pod informer syncing at startup, the ServiceAccount and
NetworkPolicy informers syncing on a run's first provisioning and release, and
leader election acquiring and renewing its Lease with `get`, `create` and
`update` only.

Adding a sandbox object kind, or reading one in another namespace, needs a
cache entry, a rule in `controller_sandbox_role.yaml`, a marker and a line in
the test's table.

A Pod the controller creates can still mount any Secret in `sproozi-agents`,
so that namespace must hold no Secrets beyond what sandboxes are meant to see.

## Revisit conditions

Revisit if sandboxes are placed in more than one namespace, if the controller
starts reading or writing objects outside `sproozi-agents`, or if the
registry lookup moves into `sproozi-agents` and the cluster-wide ConfigMap
read can go.

## Links

- [Permissions and capabilities](../reference/permissions-and-capabilities.md)
- [Security hardening](../reference/security-hardening.md#restrict-trusted-services)
- [ADR 0045](0045-budget-ledgers-are-a-custom-resource.md),
  [ADR 0049](0049-named-logins-share-a-live-store.md)
- `cmd/main.go` (`controllerCacheOptions`)
- `config/rbac/controller_manager_role.yaml`,
  `config/rbac/leader_election_role.yaml`,
  `config/agent-rbac/controller_sandbox_role.yaml`
- `test/manifests/controller_role_test.go`, `test/manifests/rbac_test.go`
