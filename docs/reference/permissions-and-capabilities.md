# Permissions and capabilities

A run requests capabilities. Policy sets their scope, and the gateway checks
each operation. Kubernetes RBAC limits the trusted services separately. See
[capabilities and gateways](../explanations/capabilities-and-gateways.md) for
the model behind these checks.

## Capability matrix

| Capability | Requested by | Also gated by | Enforced by | Result |
| --- | --- | --- | --- | --- |
| `kubernetes.read` | `AgentRun.spec.capabilities` | `AgentPolicy.spec.kubernetesRead` | shared gateway Kubernetes module using its bounded read identity | read-only cluster investigation |
| `github.pull_request` | `AgentRun.spec.capabilities` | `AgentPolicy.spec.githubPullRequest` | shared gateway GitHub module with GitHub App credentials | PR publication against approved repos |
| `model.inference` | `AgentRun.spec.capabilities` | optional `AgentPolicy.spec.budgets[model.inference]` | shared gateway model module | model access with reservation and usage accounting; current ceiling limitations apply |
| `packages.install` | `AgentRun.spec.capabilities` | `AgentPolicy.spec.packagesInstall` ecosystem, artifacts, SHA-256 digests and dependencies | shared gateway PyPI module | exact locked wheel downloads |
| `mcp.<server>` | `AgentRun.spec.capabilities` | `AgentPolicy.spec.mcpServers[server].tools` and optional argument schemas | configured remote MCP bridge, with gateway-only provider credentials | approved tools and bounded argument scope, Protocol tier |
| `network.egress` | `AgentRun.spec.capabilities` | `AgentPolicy.spec.egressProfiles` and `AgentTemplate.spec.egressProfiles` | shared gateway egress module | exact outbound destinations only |

## Kubernetes read scope

The workload ServiceAccount has no Kubernetes API grant. The shared gateway's
resource-read permissions for agent investigation are:

- `get`, `list`, `watch`
- core/v1 resources: `pods`, `pods/log`, `events`, `services`
- apps/v1 resources: `deployments`, `replicasets`, `statefulsets`

The group/version/resource combination is part of authorization. A matching
resource name under another API group or version is denied. Only `pods/log` is
an allowed subresource. Discovery is limited to the supported core/apps v1 paths.
The handler removes all `Impersonate-*` headers and refuses redirects so the
forwarded operation stays bound to the authorized target.

Query parameters are bounded:

| Parameter | Allowed | Denial body (HTTP 403) |
| --- | --- | --- |
| `watch` | `true`, `1` or no value for a watch, `false` or `0` for a list, as the API server reads them | `kubernetes request denied` |
| `timeoutSeconds`, for example on a watch | 1 to 300 | `kubernetes request denied: timeoutSeconds must be an integer from 1 to 300` |
| `limit` on a list | 1 to 5000 | `kubernetes request denied: limit must be an integer from 1 to 5000` |
| `continue` | at most 2048 characters | `kubernetes request denied` |
| `labelSelector`, `fieldSelector` | at most 2048 characters each | `kubernetes request denied` |

A parameter given twice, and any parameter the gateway does not know, such as
`follow` or `dryRun`, is denied.

Named watches are not permitted; watch a collection with a field selector
instead.

Each forwarded read has a time limit. Every read ends at the request
deadline, 10 seconds before the
[inspected connection](../../GLOSSARY.md#inspected-connection) that carries it
closes, so no read lasts more than 4 minutes 50 seconds (290 seconds) from
the CONNECT, and less on a connection the harness opened earlier. A watch
therefore lasts its `timeoutSeconds` (1 to 300) or until the request deadline,
whichever comes first, so in practice at most about 290 seconds. A watch
without `timeoutSeconds` is treated as 300 seconds and so also ends at the
request deadline. The API server normally ends a watch at its
`timeoutSeconds`; if it hasn't, the gateway closes it 5 seconds later. A get,
list or log read has 120 seconds to complete, so follow logs with repeated
reads rather than one long stream. When the request deadline ends a watch, the
client sees it end, as it would at `timeoutSeconds`.

The gateway forwards at most 8 MiB of each response body. It has already sent
the upstream status and headers by then, so it can't send a denial. A chunked
response, which includes every watch, then ends at 8 MiB as if it were
complete: the client sees a truncated list body, which fails to decode, or a
watch that ended, not an HTTP error. A response with a `Content-Length`
instead closes the connection early, which the client reports as an
unexpected end of file. Use `limit` and `continue` to page large lists, and
`timeoutSeconds` to end watches before they reach the cap.

The investigation route does not authorize:

- `secrets`
- `configmaps`
- `pods/exec`
- `pods/attach`
- `pods/portforward`

The shared gateway additionally authorizes each normalized `kubectl` operation
against the run's resolved namespace and resource scope; direct API-server
access is not a supported path.

## Trusted service identities

| ServiceAccount | Main permissions |
| --- | --- |
| `controller-manager` | cluster-wide: manage Run status; read runtime/policy/template objects; get ConfigMaps (a managed run's registration and profile archive in its own namespace). In `sproozi-agents` only (`config/agent-rbac`): get, list, watch, create and delete Pods and ServiceAccounts; get, list, watch, create, update and delete NetworkPolicies; get, create and delete contract ConfigMaps; get and create login claims. In `sproozi-system`: get, create and update its leader-election Lease, and create and patch events; no ConfigMaps. The optional metrics overlay adds TokenReviews and SubjectAccessReviews |
| `shared-gateway` | `tokenreviews`, read ServiceAccounts and run/policy/template objects, bounded Kubernetes reads, get, list, create, update and delete of `budgetledgers` in `sproozi-system` only, and no ConfigMap writes there (`list` for the minute-by-minute sweep of expired leases, `delete` to remove settled ledgers of deleted runs), read-only `get` of session registration ConfigMaps in each namespace where managed runs live, bound by the cluster executor examples in `sproozi-sessions` and `sproozi-claude-sessions` (the install binds none), mounted provider credentials, and get/update of the rotating ChatGPT credential Secret |
| `sproozi-certificates` (optional, `config/certificates`) | In `sproozi-system`: get and update of the two precreated Secrets `sproozi-certificate-authority` and `sproozi-gateway-tls` only, with no list, watch or create. In `sproozi-agents`: get and create of ConfigMaps, for the immutable, certificate-only trust bundles |
| `sproozi-cli` (`config/cli-access`, in the cluster executor's namespace) | In that namespace only: list Services and EndpointSlices to find the executor, create `pods/portforward` to tunnel to it, get the `sproozi-remote-executor` ConfigMap for its serving trust, create `serviceaccounts/token` for `sproozi-cli` only (resourceNames `sproozi-cli`) to mint the short-lived token bound to the audience `sproozi-remote-executor`, and `use` on `remoteexecutors.sproozi.com`, which the executor checks with a SubjectAccessReview to accept the home principal. Its token Secret `sproozi-cli-token` is long-lived; delete and re-create it to rotate the token |
| `sproozi-work` (cluster executor examples: `examples/portable-workflows/kubernetes/owner.yaml` in `sproozi-sessions`, and the Claude Code one, `claude/owner.yaml`, in `sproozi-claude-sessions`, whose roles outside it are named `sproozi-claude-work`) | In its own namespace: get AgentTemplates, AgentPolicies and AgentRuntimes; get, create and patch AgentRuns; get, create and update ConfigMaps (session registrations). In `sproozi-agents`: get, patch and delete Pods, create `pods/exec`, and get `pods/log` (the supervisor's exit report). In `sproozi-system`: get, create and update `budgetledgers` (run accounts), and no ConfigMaps. Cluster-wide: `system:auth-delegator`, for TokenReviews and SubjectAccessReviews. None of these is limited to its own runs; see [security hardening](security-hardening.md) |
| `sproozi-tasks` (task service example, `examples/orchestration/task-service.yaml`) | In `sproozi-system` only: get, create and patch AgentRuns, and get AgentTemplates and AgentPolicies |

## Current enforcement caveats

- each run has a dedicated ServiceAccount and gateway-audience token; the gateway must bind namespace, name, and UID to the active run
- `github.pull_request` should be paired with GitHub branch protection or rulesets; the proxy should not be treated as a generic protected-branch engine
- `github.pull_request` can run agent-written code in the repository's CI; see [Treat agent branches as untrusted in CI](security-hardening.md#treat-agent-branches-as-untrusted-in-ci)
- `model.inference` reservations survive gateway restarts, but output-only admission estimates can undercount total consumption; token and cost limits are not hard spending ceilings
- for operator compensating controls, see [Security hardening](security-hardening.md)

## Capabilities and credentials

A capability names an operation the run requests. It does not contain provider
credentials or bypass other checks. The sandbox asks the gateway to perform
approved work. The gateway checks run identity, capabilities, current policy,
lifecycle and operation scope. Network and upstream restrictions also apply.
