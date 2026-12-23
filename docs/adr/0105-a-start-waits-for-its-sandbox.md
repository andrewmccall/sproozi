# 0105: A start waits for its sandbox for as long as it can still come

Status: accepted
Date: 2026-12-23

Extends [ADR 0067](0067-a-start-ends-when-its-run-has-ended.md), which ends a
start that can never succeed: this record says what happens to one that still
can. Adds one form of fence evidence to
[ADR 0010](0010-managed-session-authority-and-admission.md), and one answer to
the protocol of
[ADR 0036](0036-remote-executors-through-kubeconfig-contexts.md).

## Problem and constraints

An interactive session's Pod had two minutes to run. The bound came with the
first portable sessions, where one `Prepare` call waited for the Pod inside one
request. It kept a request, and the launch's lock, from being held without end.
It said nothing about the start itself, but it ended it: after two minutes
`Prepare` failed, its owner took that for a failure only `recover` may retry, and
the session stayed `preparing` after its Pod ran.

- The cluster executor's driver noted `unavailable` and stopped driving the
  session.
- A `move` failed at home, and nothing at home repeated it.
- The CLI printed that it waited and never why, and `run --cluster` kept waiting
  for a session that nobody was starting.

A first start on a node commonly takes longer than two minutes, because the agent
image is over 1 GB. A full cluster, or an AgentRun queued under a concurrency
cap, can take hours. A person who starts such a session wants it to start. Limits
that end work by themselves are for unattended work
([ADR 0056](0056-whoever-starts-work-sets-its-deadline.md)).

What has to hold meanwhile:

- `stop`, `cancel` and `rm` are answered promptly.
- A start that can never succeed ends with its reason.
- One visit has one registration, one AgentRun and one writer, however often its
  start is repeated.

## Decision

1. **One `Prepare` is one round.** The Kubernetes placement waits 10 seconds for
   the Pod, for a task as for an interactive visit. If the Pod does not run and
   the start is not refused, it answers `StartPending` with why it waits. That is
   an answer, not a failure: the journal holds the start as it was.
2. **The owner repeats the round** until the sandbox runs, the placement refuses
   the start, its deadline ends it or a person does. The executor's driver does so
   for a session the cluster owns, after a second's pause and after a restart too.
   The local service does so inside a `move` or `recover`, after two seconds.
   Every round replays the same journaled operation, so it adopts the
   registration, run and Pod the earlier ones made.
3. **Nothing is locked between rounds.** `cancel` interrupts a round in progress,
   as it always could. `stop` and `rm` are refused at once and name `cancel`,
   since nothing runs yet that could be stopped with its work.
4. **`Inspect` says why a preparing visit waits**, in `Observation.Waiting`,
   whenever `Prepare` would only wait. The coordinator then answers
   `StartPending` without a `Prepare`, so a waiting `move` does not send its
   checkpoint again in every round.
5. **An outage does not end a wait.** Once a start was seen to wait, its owner
   repeats it through two minutes of attempts whose outcome is unknown, such as a
   restart of the executor or the API server. After that it fails as before, and
   `recover` continues it.
6. **The reason comes from what the executor already reads**: the AgentRun's
   `Ready` condition, the Pod's `PodScheduled` condition and its containers'
   waiting states. The controller, the scheduler and the kubelet write those, never
   the sandbox. The reason is cut to 512 printable bytes, and the CLI escapes
   control characters again. No permission was added.
7. **More starts are refused as ADR 0067 refuses one.** A start also ends when its
   Pod is being deleted, or when its agent or checkpoint helper ended before the
   session started: neither is started again, and nothing else would end it. The
   reason names the Pod and the exit code, never the container's own message.

### The protocol

`prepare` answers `start_pending` (503) with the reason in `waiting`, and an
inspected observation has a `waiting` field. Only a client that names
`observation.waiting` among the fields it knows
([ADR 0083](0083-a-stop-leaves-out-what-its-capture-refuses.md)) gets either.
For an older one, the executor repeats the rounds inside the request for two
minutes and then answers `unavailable`, as it did. A newer home meets an older
executor's `unavailable` as it always did. Neither side needs the other to update
first.

### Evidence that an agent never ran

Cancelling a start needs proof that its agent does not run (ADR 0010). A Pod with
no node had such proof
([ADR 0057](0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md),
section 13). A Pod whose node still downloads the image had none: no container
exists whose end a runtime could report, and the kubelet makes up a
`ContainerStatusUnknown` termination. The cancellation timed out after 30
seconds, stayed `unknown-stop`, and the writer-fence finalizer kept the Pod.
So a session cancelled while its image downloaded could not end.

The agent of a Pod is now also fenced when both of these hold:

- The Pod's phase is `Failed` or `Succeeded`, and the Pod garbage collector did
  not set it. The kubelet reports a terminal phase only once it has ended every
  container of the Pod, and never leaves it. The garbage collector sets `Failed`
  for a Pod whose node is gone, which may still run it; it marks the Pod with a
  `DisruptionTarget` condition whose reason is `DeletionByPodGC`.
- No status of the agent container shows a trace of one: no container ID, no
  running state and no earlier termination. The kubelet reports the ID of each
  container its runtime created.

`ContainerStatusUnknown` alone still proves nothing. A container with an ID still
needs the termination its runtime reported. The rule trusts the kubelet for the
absence of a container, as the older rule trusts it for the end of one. A visit
fenced this way was never activated, so its registration never authorized a call.

## Alternatives

- **Raise the bound.** Simplest, but any number is wrong for some cluster, and a
  longer request holds the lock and the connection longer.
- **Wait inside one request with no bound.** The connection between the CLI's
  machine and the executor is a port-forward that load balancers cut, and the
  reason would need a stream.
- **Watch the Pod and start when it runs.** Fewer reads, but a second path that
  starts a visit, and a watch to keep alive across restarts. A round every eleven
  seconds costs a few reads.
- **Repeat only from the CLI.** The wait would end with the terminal that asked,
  and `run -d` would never start.
- **Read the Pod's events**, which tell a download from the creation of a
  container. The executor may not read events, and its Role would have to grow for
  one word in a message.
- **End a start whose image cannot be pulled.** A wrong image name never
  recovers, but a registry outage or a missing pull secret does, and the kubelet
  reports them alike. The reason is shown, and the person decides.
- **Fence on the deletion of a Pod with no container ID.** Quicker, but a kubelet
  can create the container between the reading and the deletion it has not seen.

## Consequences

- A session with no deadline can wait for ever. `status` and the waiting command
  say why, and `cancel` ends it.
- A task's start works in the same rounds, and now shows why it waits.
- A waiting `move` or `recover` holds one of the local service's 16 control
  connections, and the CLI opens a second briefly every two seconds to ask why.
- The local service does not continue a waiting `move` by itself after it
  restarts, as for every interrupted move: `recover` does.
- The reason cannot tell a download from the creation of a container until the
  kubelet reports an error.
- The kubelet's behaviour that the new evidence rests on was read in Kubernetes
  1.33's source (`TerminatePod` in `pkg/kubelet/status`, and `pkg/controller/podgc`).

## Revisit conditions

- The kubelet reports a terminal phase before the Pod's containers ended, or drops
  the ID of a container it created.
- Something else than the garbage collector sets a Pod's phase in place of its
  kubelet.
- Pods get a status that tells an image download apart, so the reason could say so.
- The local service learns to continue interrupted moves by itself; a waiting one
  should then continue too.

## Links

- Implementation: `internal/session/waiting.go`,
  `internal/runtime/kubernetes/placement/lifecycle.go` (`waitPod`, `startRefusal`,
  `neverRanFence`), `internal/runtime/kubernetes/sandboxpod/observe.go`
  (`Waiting`, `NeverRan`), `internal/work/driver.go`,
  `internal/session/home/waiting.go`, `internal/session/profile/server.go`
- Tests: `internal/runtime/kubernetes/placement/slow_start_test.go`,
  `internal/session/home/waiting_test.go`,
  `internal/session/profile/start_pending_test.go`,
  `internal/session/waiting_test.go`, `cmd/sproozi/waiting_test.go`
- Reference: [session commands](../reference/session-commands.md#status-and-listing-output),
  [cluster executors](../reference/cluster-executors.md#placement-outcomes)
