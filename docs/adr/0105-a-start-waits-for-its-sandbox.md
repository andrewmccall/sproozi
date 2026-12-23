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
   It gives no reason once the executor, its template or its policy denies the
   visit, so `Prepare` refuses it in the next round, also when the image never
   comes. The denial then ends the move, its Pod fenced
   ([ADR 0104](0104-a-denied-move-ends-with-its-work-kept.md)). A session that the
   cluster owns stops waiting and says that it is denied, as for any denial, until
   `recover` or `cancel`.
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
   session started: the Pod's restart policy is `Never`, and nothing else would end it. The
   reason names the Pod and the exit code, never the container's own message.
8. **That holds until the session is activated, not only until its sandbox runs.**
   A move can be cut after the executor prepared the visit. If its Pod then goes,
   ends or is gone, `Inspect` reports the visit `preparing` again and `Prepare`
   refuses it, so the coordinator ends the start through the usual fence: by
   aborting the preparation, or the incarnation it already knows. An abort that
   could not prove the end is repeated the same way. A failed read of the
   run or the Pod decides nothing: the start stays pending.
   A visit that was activated, its reply lost, is different: the session may have
   been used there. `Inspect` reports it `active` while its Pod goes or once it is
   gone, so home records the visit, and its stop says that later work is lost. It
   never ends as a start that did not happen.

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

The agent of a Pod is now also fenced when the Pod's own kubelet reported that it
ended the Pod and found no agent container. That report is:

- the phase `Failed` or `Succeeded`, and
- an agent status whose termination has the reason `ContainerStatusUnknown`, with
  no container ID in the status or in the termination, and no earlier
  termination.

An earlier termination is excluded because the kubelet records one, and drops the
ID, for a container that it saw running and then lost.

The kubelet writes that shape in one place, `TerminatePod`, for each container
that has no termination yet. Its one caller is the last step of
`SyncTerminatedPod`. By then the kubelet has stopped the Pod's containers, asked the
runtime again and found none running, and it never starts another container for
that Pod. So the shape follows the end of the Pod, whoever set the phase.

The writer-fence finalizer keeps the Pod, and with it that report, until the
executor recorded the fence. So it does not matter whether the executor or the
controller deleted the Pod, or how long after it the executor looks.

A terminal phase alone proves nothing, because it can also come before, or without,
that end:

- The Pod garbage collector fails the Pods of a node that is gone, and Pods being
  deleted from a node marked `node.kubernetes.io/out-of-service`. Such a node may
  still run the agent, or have created it since its last report. Only the first
  kind gets a `DisruptionTarget` condition, so a missing condition does not show who
  set the phase. Neither changes a container's status.
- A kubelet that rejects a Pod reports it `Failed` without any container status.
  After a kubelet restart that can be a Pod whose containers it has yet to stop.

These stay unproven, and the visit `unknown-stop`, until the kubelet writes its last
report:

- a `ContainerStatusUnknown` termination of a container with an ID. The kubelet can
  write that one before it stops the container;
- an agent with no status, or one still waiting, whatever the phase;
- a Pod with init containers that had not all finished. The kubelet marks those and
  leaves the agent waiting. A runtime with init containers is refused, so only
  something else could add them;
- a Pod whose node does not come back. An administrator has to settle that, as for
  an agent that ran;
- a Pod that is gone without such a report, because someone removed its finalizer.
  Nothing can prove that one later, so repeating a command does not help.

A container with an ID still needs the termination its runtime reported. A visit
fenced by the new evidence was never activated, so its registration never
authorized a call.

This was read in the source of Kubernetes v1.32.0 to v1.38.0, the releases that
Sproozi supports today, and is the same in each: `TerminatePod` in
`pkg/kubelet/status/status_manager.go`; `SyncTerminatingPod`, `SyncTerminatedPod` and
`rejectPod` in `pkg/kubelet/kubelet.go`; `convertToAPIContainerStatuses` in
`pkg/kubelet/kubelet_pods.go`; `pkg/kubelet/pod_workers.go`; and `gcOrphaned`,
`gcTerminating` and `markFailedAndDeletePod` in
`pkg/controller/podgc/gc_controller.go`. The node lifecycle and disruption
controllers, taint eviction, the scheduler's preemption and the eviction API write no
container status.

The kubelet reports the end only after it stopped preparing the Pod. Before
Kubernetes 1.38, its `SyncPod` finishes an image download that it began, although
the Pod is being deleted. A `cancel` in the middle of a long download then stays
unproven for as long as the download takes, and ends `unknown-stop` after 30
seconds. `recover` finishes it once the kubelet reported the end. The agent may
be created and stopped again in between; its registration is already cancelled, so
the gateway refuses it. From 1.38 the kubelet abandons the download.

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
  reports them all as `ImagePullBackOff` between its attempts. The reason is shown,
  and the person decides.
- **Fence on the deletion of a Pod with no container ID.** Quicker, but a kubelet
  can create the container between the reading and the deletion it has not seen.
- **Fence on a terminal phase unless the garbage collector marked the Pod.** It
  would also end a Pod whose last status has no agent, but the collector does not
  mark every Pod it fails, and a rejected Pod may have run.
- **Fence on the Pod's `Ready` condition**, whose reason is `PodFailed` in a kubelet's
  report of a failed Pod. The kubelet leaves it out for a Pod deleted while its image
  downloads, because `TerminatePod` changes the phase and not the conditions. One
  that returns to a Pod the garbage collector failed writes it before it stops the
  containers.
- **Read `managedFields` for who set the phase.** A distribution such as k3s runs the
  kubelet and the controllers under one name.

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
- A `cancel` during a long image download can need a `recover` afterwards on
  Kubernetes before 1.38.
- The new evidence rests on the kubelet's source, not on a documented API. A release
  that changes the shape makes a cancellation unproven, which `status` shows. One that
  wrote the shape before the Pod's end would make it wrong.

## Revisit conditions

- Sproozi supports a new Kubernetes minor release: check `TerminatePod`, its callers
  and the other writers of a container status again.
- The kubelet writes a `ContainerStatusUnknown` termination without a container ID
  before the Pod's containers ended, or something else writes one.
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
  `internal/runtime/kubernetes/placement/prepared_pod_test.go`,
  `internal/session/home/waiting_test.go`,
  `internal/session/profile/start_pending_test.go`,
  `internal/session/waiting_test.go`, `cmd/sproozi/waiting_test.go`
- Reference: [session commands](../reference/session-commands.md#status-and-listing-output),
  [cluster executors](../reference/cluster-executors.md#placement-outcomes)
