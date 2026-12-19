# 0084: Each namespace has its own sign-ins

Status: accepted
Date: 2026-12-05

Partly supersedes [ADR 0049](0049-named-logins-share-a-live-store.md): its
Kubernetes claim name, `sproozi-login-<harness>-<login>`, and its rule that
every session of one login shares the claim, which on Kubernetes held across
the whole cluster. The rest of ADR 0049 stands: a login store is a directory
the supervisor keeps in step with each running session, logins have names,
the controller creates a missing claim and never deletes it, and Docker
volumes are as before.

Amended 2026-12-19: the controller may now also `get` claims in
`sproozi-agents`, for the reason in
[ADR 0092](0092-the-controller-reaches-sandbox-objects-only-in-sproozi-agents.md).
It uses the labels below to check a claim whose create was refused. It still
does not adopt old claims: the reason against that, that nothing records whose
they are, has not changed.

## Problem and constraints

`AgentRuntime`, `AgentTemplate` and `AgentPolicy` are namespaced, and
different people can administer different namespaces. Every sign-in a sandbox
uses lives in `sproozi-agents`, where the sandbox Pods run, and before this
record its name depended only on what a runtime's author wrote:

- **Claims.** Every runtime with `signIn.claims` for one harness mounted the
  same read-write claim, `sproozi-login-<harness>-<login>`. A runtime in
  `team-b` could read `team-a`'s refresh token, and the supervisor would write
  whatever `team-b`'s session did back into `team-a`'s store.
- **Secrets.** `signIn.secretName` could name any Secret in `sproozi-agents`,
  so a runtime in one namespace could mount the token an administrator had
  put there for another.

The owner decided on 2026-12-05 that a namespace is a boundary for sign-ins.
Constraints:

- The controller's role must not grow. It may only create claims in
  `sproozi-agents` (and, since the amendment, get them) and cannot read Secrets anywhere
  ([ADR 0092](0092-the-controller-reaches-sandbox-objects-only-in-sproozi-agents.md)).
- The part of a name that identifies the namespace must come from the
  API server, not from a field a run's, template's or registration's author
  fills in. A login name is chosen by whoever starts a session (`--login`).
- Names must stay valid: a claim or Secret name is a DNS subdomain of at most
  253 characters.

## Decision

- **A claim is named for its runtime's namespace:**
  `<namespace>.sproozi-login-<harness>-<login>` in `sproozi-agents`.
  `LoginClaim` takes the runtime as read from the API server and a login, and
  is the only code that builds the name; it uses the runtime's
  `metadata.namespace` and `clientConfig.harness`. The runtime is always read
  from the run's own namespace (the controller) or the executor's own
  namespace (the remote executor's placement), so only being in a namespace
  gives a name its prefix. A managed session's runtime has passed the managed
  harness rule, so its harness is the session's.
- **The dot makes the prefix unforgeable.** Namespace names are DNS labels
  and hold no dot, and neither do harness or login names, so two names agree
  only if their namespaces do. The longest name, a 63-character namespace with
  `claude-code` and a 24-character login, is 114 characters.
- **Sessions of one login in one namespace still share its claim,** as ADR
  0049 describes, whatever runtime of that namespace they use. Runtimes in
  different namespaces never share one.
- **New claims are labelled** `sproozi.com/login-namespace=<namespace>`
  beside `sproozi.com/login=true`, so an administrator can list a namespace's
  logins.
- **A sign-in Secret must be named for its runtime's namespace:**
  `signIn.secretName` must start with `<namespace>.`, such as
  `team-a.claude-sign-in`. The check is part of the runtime's template rules
  (`validateTemplate`), which run admission, the check before a Pod is built
  and the remote executor's `ValidateManagedTemplate` all apply, so a runtime
  that breaks it fails its run with `RuntimeInvalid` and a message naming the
  prefix and the fix. The CRD's `secretName` pattern now accepts a DNS
  subdomain, dots included.
- **A store under the old name is not adopted.** Nothing mounts
  `sproozi-login-<harness>-<login>` any more; the first run of each namespace
  gets a new, empty claim and signs in again, and the old claim stays until an
  administrator deletes it. Claims have carried `sproozi.com/login=true` since
  ADR 0049, and only new ones carry `sproozi.com/login-namespace`, so
  `kubectl -n sproozi-agents delete pvc -l
  'sproozi.com/login=true,!sproozi.com/login-namespace'` removes exactly the old
  ones. A Pod that already runs keeps the claim or Secret it was built with
  ([ADR 0077](0077-runtime-rules-gate-the-building-of-a-pod.md)).

## Alternatives

- **`sproozi-login-<namespace>-<harness>-<login>`, with hyphens.** Readable,
  but forgeable: login names hold hyphens. Namespace `team` with login
  `x-codex-y` and namespace `team-codex-x` with login `y` both give
  `sproozi-login-team-codex-x-codex-y`, and the person who picks the login
  picks the collision.
- **A hash of the namespace, `sproozi-login-<16 hex>-<harness>-<login>`.**
  Unforgeable and of conventional shape, but an administrator cannot see
  whose login a claim is, and the Kind fixture would have to recompute the
  hash. The dot gives the same guarantee and stays readable.
- **Label each claim and Secret with its namespace and refuse a mismatch.**
  The controller would need `get` on Secrets in `sproozi-agents`, a wider
  role than today's, and a label is written by whoever creates the object,
  where a name prefix is checked against the runtime alone.
- **Keep the Secret in the runtime's namespace and copy it per run.** The
  controller would need to read Secrets in every namespace, and a copy is one
  more credential to clean up.
- **Adopt an old claim for one namespace.** Nothing records which namespace
  an old claim belonged to, so the first runtime to run after the upgrade
  would take it, which is the defect this record fixes. Seeing old claims at
  all would need `get` on claims.
- **Say that a login is shared across the cluster.** Rejected by the owner's
  decision that namespaces are a boundary for sign-ins.

## Tradeoffs and consequences

- After the upgrade every namespace signs each login in again once, and each
  administrator of a Secret-form runtime recreates the Secret as
  `<namespace>.<name>` and updates `secretName`. Until then that runtime's new
  runs fail with `RuntimeInvalid`.
- Two remote executors in different namespaces no longer share a login: a
  session that moves between them signs in at each, as it already did between
  Docker and Kubernetes.
- Old claims keep their storage until an administrator deletes them.
- Claim and Secret names now hold a dot, which is unusual in Kubernetes
  names but valid for both kinds; no field derived from them needs a DNS
  label.
- Runtime authors are still administrators for Sproozi
  ([security hardening](../reference/security-hardening.md#treat-runtime-and-policy-authors-as-administrators)).
  This record keeps one namespace's workloads, and a runtime written for
  another namespace, away from a sign-in; it does not make namespaces a
  boundary for anything else. A runtime's Pod template can still name any
  ConfigMap in `sproozi-agents`, a run's contract included, and any image
  pull Secret there.

## Revisit when

- The controller gains read access to claims or Secrets in `sproozi-agents`
  for another reason, which would make a label check or a one-time adoption
  cheap.
- Namespaces stop being the unit of administration, for example if a runtime
  can be shared across namespaces.

## Links

- [AgentRuntime reference](../reference/agentruntime.md#harness-sign-in)
- [Security hardening](../reference/security-hardening.md)
- [ADR 0049](0049-named-logins-share-a-live-store.md),
  [ADR 0092](0092-the-controller-reaches-sandbox-objects-only-in-sproozi-agents.md),
  [ADR 0077](0077-runtime-rules-gate-the-building-of-a-pod.md)
- Implementation: `internal/runtime/kubernetes/sandbox.go` (`LoginClaim`,
  `ensureLoginClaim`, `validateTemplate`), `internal/runtime/kubernetes/managed.go`
  (`useSessionLogin`)
- Evidence: `internal/runtime/kubernetes/login_test.go`,
  `test/envtest/login_test.go`
