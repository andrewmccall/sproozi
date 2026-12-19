# Future architecture

These notes describe proposed extensions. They do not add requirements to the
current setup guides.

Kubernetes runs, five stock harnesses, native and configured HTTPS MCP, and
persistent Hermes delegation are implemented. Controlled Codex, Claude Code and
GitHub Copilot CLI sessions can move between Docker and Kubernetes. Retained cluster tasks, local
resume, configured Projects and exact-revision launches are also implemented.
See the [current architecture](../system-architecture.md), [Move a live session between Docker and Kubernetes](../../guides/session-mobility.md) and [Run a task in a cluster, then resume it locally](../../guides/portable-workflows.md) for setup and limits.

## Remaining directions

| Direction | Question | Main constraint |
| --- | --- | --- |
| [DNS egress containment](dns-egress.md) | Sandboxes now resolve no names ([ADR 0040](../../adr/0040-sandboxes-reach-the-gateway-without-dns.md)). Remaining: how should a workload that must resolve other names do so? | Keep external-name queries inside gateway policy, audit and accounting |
| [WebSocket model traffic](websocket-model-traffic.md) | How should the gateway inspect and count model calls a client makes over a WebSocket? | Per-call reservation, settlement and cut-off inside one connection |
| [Managed MCP](managed-mcp-servers.md) | How should Sproozi own server lifecycle and upstream restrictions? | Separate server credentials and lifecycle |
| [Managed harness configuration and trust](managed-harness-configuration-and-trust.md) | How should managed sessions receive protected integrations, approved skills and access diagnostics? | Preserve enforced authority across configuration layers and future access requests |
| [Simplified local client onboarding](simplified-local-client-onboarding.md) | Largely implemented; see [ADR 0029](../../adr/0029-local-provisioning-and-lifecycle.md) and [ADR 0030](../../adr/0030-kubernetes-release-assets-and-certificates.md). Remaining: writable shared agent state, platform service managers, image migration, Linux and Windows acceptance | Preserve native harness UX and trusted credential boundaries; keep Kubernetes installation operator-owned |
| [Further runtimes](execution-runtimes.md) | Which additional placements can enforce the approved intent? | Equivalent permission, network, stop and accounting guarantees |
| [Harness and client compatibility](harness-portability.md) | Which additional harnesses and clients support session continuity? | Client-specific state and connection support |
| [Session extensions](session-mobility.md) | How should adoption, enterprise profiles and retention broaden the current session? | Stop the original writer and approve destination access independently |
| [Event webhooks](event-webhooks.md) | How should external events start runs again? ([ADR 0043](../../adr/0043-remove-the-event-webhook.md) removed the first receiver.) | A supported, signed sender and exactly-once delivery |
| [Telemetry](telemetry.md) | Where would traces, metrics and an export to a collector attach, and what may leave the cluster? | Keep content and credentials out; keep the gateway's outbound rules |

## Execution roadmap extensions

These notes preserve the requested future questions. They do not add dependencies
to the current cluster work, Project or workspace-revision workflow.

- [Session forks and conversation checkpoints](session-forking-and-checkpoints.md)
- [Multiplayer sessions](multiplayer-sessions.md)
- [Agent communication](agent-to-agent-communication.md)
- [Shared workspace reconciliation](shared-workspace-reconciliation.md)
- [Returning a session's work to your repository](returning-work-to-the-user.md)
- [Workspace memory and indexing](workspace-memory-and-indexing.md)
- [Cross-harness context handoff](cross-harness-handoff.md)
- [Project permissions and membership](project-permissions-and-membership.md)
