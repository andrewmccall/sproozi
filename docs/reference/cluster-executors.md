# Cluster executor access through a kubeconfig context

The CLI and this machine's Sproozi service reach a
[cluster executor](../../GLOSSARY.md#cluster-executor) through a kubeconfig
[context](../../GLOSSARY.md#context): the developer's Kubernetes identity finds
the executor in a namespace, opens a port-forward to its Pod and runs the
executor's TLS protocol over it. No load balancer, hand-copied CA or token file
is needed. [ADR 0036](../adr/0036-remote-executors-through-kubeconfig-contexts.md)
records why.

[Cluster commands](session-commands.md#cluster-commands) take `--context` and
`--namespace`. `run --cluster`, `sessions --cluster`, `status`, `cancel` and
`recover` reach the cluster from the CLI. `move --cluster` and `pull` send the
selection to the service, which reaches the cluster from its own environment.
The executor also runs [interactive sessions](#interactive-sessions) of its
own.

## Selecting the context and namespace

| Input | Meaning |
| --- | --- |
| no `--context` | The context named `sproozi` in the default kubeconfig: the files in `KUBECONFIG`, else `~/.kube/config`. |
| `--context NAME` | That context, when the default kubeconfig defines a context with exactly this name. |
| `--context PATH` | Otherwise, an existing kubeconfig file; its current context is used. A context of the same name wins over a file. |
| `--namespace NS` | The executor's namespace. Without it, the context's namespace, else `default`. |

The service records each executor it reaches in `executors.json` in its
directory (mode `0600`): the executor's name, harness and checkpoint limit, and
the absolute kubeconfig files, context and namespace that reached it. It keeps
using them after the command exits and after a restart, and connects only when
a session needs the executor. A later `kubectl config use-context`, or a
different `KUBECONFIG` in the service's environment, does not change them. The
service reloads the files on each new connection, so a refreshed credential is used.
Exec credential plugins run in the service's environment, so their binaries
must be on its `PATH`. Reaching the same executor name through another context
or file points the record at that one.

Several machines can reach one executor with the same credential. Each
service names its pulls by a random ID it keeps in `service-id.json` beside
`executors.json`, so [a session goes to one of them](session-commands.md#cluster-commands).

`move ID --local` needs no context: the service already knows where the
session is. `pull ID` uses the default context unless `--context` names
another; a pull the service already began continues from its recorded executor
whatever the retry names.

The context's own credential goes only to the Kubernetes API server, never to
the executor. On each connection the CLI or service asks the API server for a
short-lived token for the `sproozi-cli` ServiceAccount in the executor's
namespace (a TokenRequest, valid for at most an hour), bound to the audience
`sproozi-remote-executor`, and sends the executor that token alone. The
executor's TokenReview accepts only that audience, and the API server does not
accept it, so an executor that is compromised or impersonated cannot replay a
caller's token against the cluster. The service connects again, minting a new
token, five minutes before the current one expires.

Any context that may create that token works: the `sproozi` context below, or
an administrator's context, including one that signs in with an exec plugin or a
client certificate. Whatever context you use, the executor sees the
`sproozi-cli` identity, and RBAC decides on that identity.

| Message begins | Fix |
| --- | --- |
| `the kubeconfig … has no context named "sproozi"` | Create the context as shown [below](#create-the-sproozi-context), or pass `--context`. |
| `--context "X" is neither a context in the kubeconfig … nor an existing kubeconfig file` | Pass a context from the listed names, or a path to a kubeconfig file. |
| `--context "X" was read as the kubeconfig file …, which sets no current context` | Run the printed `kubectl --kubeconfig FILE config use-context NAME`. |
| `no cluster executor in namespace "NS"` | Pass `--namespace` with the executor's namespace, or ask the administrator to install it there. |
| `your Kubernetes user (…) may not …` | Pass `--namespace` if the executor is elsewhere; otherwise sign in as `sproozi-cli`, whose Role grants it. |
| `the cluster rejected the credentials of …` | The context's token is invalid or expired; write a new token into it. |
| `the cluster executor … refused your Kubernetes user` | The identity lacks `use` on `remoteexecutors.sproozi.com`; bind the `sproozi-cli` Role. |
| `your Kubernetes user (…) may not create a token for the ServiceAccount sproozi-cli` | Bind the `sproozi-cli` Role, which grants `create` on `serviceaccounts/token` for `sproozi-cli`, or use a context that has it. |
| `namespace "NS" has no ServiceAccount sproozi-cli` | Ask the administrator to apply `cli-access` (`config/cli-access`, or `sproozi-release/cli-access/`) in that namespace. |
| `the cluster executor … could not authenticate the sproozi-cli token` | The executor's TokenReview rejected the minted token. An executor older than this client does not accept the `sproozi-remote-executor` audience; ask the administrator to upgrade it. |
| `… has no ready Pod` | The executor is not running; check its Pods. |
| `the cluster executor's certificate is not trusted` | The executor's certificate must be issued by the published CA and cover `SERVICE.NAMESPACE.svc`. |
| `the cluster executor is named "local", which is this machine's own name` | Ask the administrator to give the executor another `placementName`. |
| `the Sproozi service does not know which cluster holds session …` | Pass `--context` to `pull`. |

## Placement outcomes

The service and the executor upgrade together. A placement request that fails
answers with one of these codes; status and messages never carry the
executor's own error text. The one exception is a `refused` answer's
`reason`, which names the AgentRun and its `Ready` condition, or the
AgentRuntime and the rule it breaks. A session the
executor owns also shows its owner, in its problem, the cause of an end only
an administrator can clear, which names the agent namespace and a Pod label;
that is the session's own owner, so it is shown.

| Code | HTTP status | Meaning |
| --- | --- | --- |
| `invalid_request` | 400, 404, 413, 415 | The request is malformed or names the wrong placement. |
| `denied` | 401, 403, 426 | The token or the Kubernetes user was refused, or the launch is not allowed: the template is not managed or its instructions differ from the executor's, the policy does not allow its capabilities or allowances, or its deadline is past a cap. An `activate` or `attach` is not denied for `RuntimeInvalid` because its AgentRuntime was edited since its Pod was built ([ADR 0077](../adr/0077-runtime-rules-gate-the-building-of-a-pod.md)), and an attached terminal is not cut for it. An edit that also breaks the policy's resource bounds (a limit removed or raised, a container added) still fails the run with `ResourceLimitExceeded`, and denies `activate` and `attach`. |
| `conflict` | 409 | The request conflicts with what the executor holds for that execution, or names an execution the executor [owns](#executions-the-executor-owns). |
| `expired` | 410 | The execution's deadline has passed. |
| `unsupported` | 422 | The executor cannot take this launch, such as a profile it does not keep. |
| `unavailable` | 503 | The executor could not answer. A stop is then unproven: the session becomes `unknown-stop` until `recover` or another `stop` proves it. |
| `refused` | 409 | Only `prepare`: the executor can never prepare this launch, because what it would start from has ended, such as an AgentRun that failed, was deleted or lost its registration before its Pod, or because, for a launch the executor has not registered yet, its AgentRuntime cannot launch a sandbox for it: it breaks a [container validation rule](agentruntime.md#container-validation-rules), names another harness than the executor's, or lacks the [managed shape](agentruntime.md#managed-native-sessions). The executor checks the runtime only after everything `denied` covers, so a denied caller never learns about it. Its `reason` field says why, in at most 512 printable bytes. Repeating it never helps: the service ends the start, keeping the session's work, and `resume` continues it ([ADR 0067](../adr/0067-a-start-ends-when-its-run-has-ended.md)). A service older than this code reports it as unavailable. |
| `turn_pending` | 503 | A stop is still waiting for the agent's turn, about two minutes after it asked. Its `waiting` field says what for, in at most 160 printable bytes. The session stays `stopping`, as on this machine, and `stop`, `move` or `recover` again keeps waiting. |

A code this Sproozi does not know counts as `unavailable`, so a stop is never
taken as proven. The message names the code and says `the executor is probably
newer than this Sproozi, so update Sproozi and restart its service`. A service
too old to know `turn_pending` reports `profile: invalid response` instead and
records `unknown-stop`; update the service, then `recover` resumes the stop.

### Cancelling a preparation

`abort-preparation` cancels a visit whose `prepare` never answered with an
incarnation, for example because its run waits under a concurrency cap. The
request carries only the launch, as `inspect` does; an incarnation or a
checkpoint is `invalid_request`. It is authorized like every placement
action and is never `expired`: cancelling is accepted after the deadline.
Success means no agent for that launch runs or can start; the answer has no
fields besides `version`. One request waits at most 30 seconds once no
other operation on the same visit holds it, under the service's 2-minute
wait for it ([request timeouts](#request-timeouts-and-dropped-connections)); a Pod that uses its whole termination grace is seen to
stop only by a later request. If the executor cannot prove the abort
by then, because the controller has not ended the cancelled run or a Pod's
agent container has not been seen to stop, it answers `503 unavailable`.
The session stays `unknown-stop`, and `recover` sends the same request
again, which resumes the abort. It answers `409 conflict` for a visit that
may already have run (active, stopping or stopped), and when an
administrator deleted the visit's registration or replaced its run
([session commands](session-commands.md#status-and-listing-output)).

| Service | Executor | What happens |
| --- | --- | --- |
| This release | This release | `abort-preparation`; the session ends `cancelled`. |
| This release | Older | The executor answers `404 invalid_request`. The service inspects the visit as before: one never registered is `cancelled`, one already prepared is aborted, one active or in an unknown state is refused as not a preparation, and one still preparing stays `unknown-stop` with `the cluster executor cannot abort a preparation that has not reported its Pod; it is older than this Sproozi`. Update the executor, then `recover`. |
| Older | This release | The service never sends `abort-preparation`; nothing changes. |

### Noticing an exit

`exited` asks whether the agent of an active visit that home moved to the
cluster exited by itself or at its deadline. Home's service asks every five
seconds for each such session, and before an `attach`; when the answer is yes
it stops the session through the ordinary `stop`, which keeps what
[native control](native-control.md#what-a-stopped-visit-keeps) describes and
records the exit. The request carries the launch and its incarnation, as
`stop` does; a checkpoint is `invalid_request`. It is authorized like every
placement action and is never `expired`: an agent that exited at its deadline
is still reported. The answer is `{"version":1,"exited":true}`, or no
`exited` field when the agent still runs, another operation on the visit,
such as a stop, is in progress, or the visit is stopping, stopped
or not yet active. It answers `409 conflict` for another incarnation, and
`422 unsupported` when the executor's placement cannot observe exits.

| Service | Executor | What happens |
| --- | --- | --- |
| This release | This release | `exited`; a session whose agent exited is stopped within about five seconds and shows `failed` or `retained` with its exit. |
| This release | Older | The executor answers `404 invalid_request`. The service reads it, and `unsupported`, as no exit, logs nothing, and stops asking until it next connects to the executor: after a failed request, or before its executor token expires. The session stays `active` until `stop`, as before. |
| Older | This release | The service never sends `exited`, and no other answer carries the field; nothing changes. |

### Asking about an open dialog

`dialog` asks, before home begins a `stop` or `move`, whether the agent shows a
dialog or a question that only its person can end
([ADR 0099](../adr/0099-a-stop-waits-only-for-evidence-of-unfinished-work.md)).
Its request and checks are those of `exited`. The answer is
`{"version":1,"waiting":"…"}`, or no `waiting` field when nothing is open or
the visit is not active. An older executor answers `404 invalid_request`, which
the service reads as nothing open, so the stop begins and waits as before.

### Executions the executor owns

The executor serves two surfaces over one placement, and each execution has
one [owner](../../GLOSSARY.md#owner). The placement actions (`/v1/ACTION`)
are for the executions this machine's service owns, such as one that
`move --cluster` runs on the cluster. The
[owner requests](#interactive-sessions) (`/work/ACTION`) are for the
sessions the executor owns, which it drives through its own execution
journal.

Every placement action except `describe` names an execution in its launch.
When the executor's journal holds that execution, the action answers
`409 conflict` and the executor takes no step, whatever the launch's
deadline, allowances or instructions. Stop, attach, cancel, recover or pull
such a session with its owner requests: `sproozi stop ID --cluster` and the
other `--cluster` commands, and `sproozi pull ID`. An executor that cannot
read its journal answers `503 unavailable`. Owner requests name sessions,
never launches, and reach only the executions the executor's own sessions
started; for an execution this machine owns they answer
`400 invalid_request`.

## Request timeouts and dropped connections

Each request waits as long as the executor may take over it, plus a minute for
the answer to arrive
([ADR 0036](../adr/0036-remote-executors-through-kubeconfig-contexts.md#amendment-a-stop-outlives-its-request-2026-11-16)).

| Request | The executor takes at most | The client waits |
| --- | --- | --- |
| Placement `stop`; owner `stop` and `recover` | 16 minutes 43 seconds: two 2-minute waits, for the chat to name and then its turn to end, the supervisor's 30-second wait for the agent to quit, 3 seconds after killing one that did not, and 10 seconds for its reply to be read ([native control](native-control.md)), then 12 minutes to end the container (at most 1 minute), seal usage and capture the checkpoint, whose tries share 10 minutes | 17 minutes 43 seconds |
| Placement `prepare` | 2 minutes for an interactive visit's Pod to run, plus sending and restoring the checkpoint | 8 minutes |
| Placement `abort`; owner `cancel` | The Pod's termination grace period, 30 seconds by default, and sealing usage. A wait for a deleted Pod's agent container to be seen to stop ends after 90 seconds, as on a lost node; the cancellation is then `unknown-stop`, and `recover` waits again ([ADR 0067](../adr/0067-a-start-ends-when-its-run-has-ended.md)) | 2 minutes |
| Placement `abort-preparation` | 30 seconds once no other operation on the same visit holds it ([cancelling a preparation](#cancelling-a-preparation)) | 2 minutes |
| Everything else, including placement `exited` and `dialog`, and the wait for an `attach` to be admitted | A few API calls | 45 seconds |

A stop still waiting for the turn answers `turn_pending` about two minutes
after it asked, at most four, well inside the client's wait.

When the connection drops or the client gives up during a stop, because the
laptop closed, the port-forward broke or the user pressed Ctrl-C, the executor
carries the stop on to its outcome, for at most the time in the table. The
session meanwhile reads `unknown-stop` at home, or `stopping` on the
executor. Repeat `stop`, or run `recover`, with the same operation: the retry
waits for the stop in progress and returns its result, the same checkpoint an
uninterrupted stop keeps. `stop --cluster` does this by itself after up to
three dropped connections in a row. `cancel` still interrupts the stop at
once. Other requests end with their connection and are retried the same way;
none loses state. A load balancer in front of the API server that cuts idle
connections (often after four minutes) can end a stop's request early in the
same way: the stop still finishes on the executor.

### Restarts and rollouts

On `SIGTERM` the executor stops accepting requests, gives those in flight 10
seconds and closes their connections, attachments included. It then waits up
to 16 minutes 43 seconds for the stops it carries on and refuses new ones,
interrupts any still running, waits up to 15 seconds for them to return, and
exits. For a stop in flight at a rollout to finish, set the executor Pod's
`terminationGracePeriodSeconds` above 1028 seconds; the
[examples](../../examples/portable-workflows/kubernetes/owner.yaml) set 1080.
With less, the kubelet kills the executor at the grace period. That is
safe, since nothing half-written is kept, but like an interrupted stop it
loses the reply of an agent's stop in flight: the retry then saves a Claude Code
visit as one whose agent ended by itself; a Codex visit whose supervisor finished the
handoff is stopped gracefully by the retry, which captures its conversation
([native control](native-control.md#exit-reports)). The
executor logs `Interrupted stops still running after … at shutdown; repeat
each stop to finish it` when it had to interrupt any, and `Exited without
closing the placement: …` when one still ran 15 seconds later.

Stops of one visit with the same launch and incarnation share one run: a
repeated stop while one runs gets that one's answer. An abort that names
another incarnation answers `conflict` only once the visit's stop ends, which
can be after home's two-minute wait for an abort.

### Changing the executor's harness, placement name, instructions or template

The executor still starts when its `harness`, `placementName`,
`instructionDigest` or `templateName` differs from the one a kept session
started under. Such a session starts no more work: its first visit does not
start, and `resume` and `attach` answer `conflict`. `list`, `info`, `begin`,
`claim`, `remove` and new work whose `workspaceFrom` names it work as
before, and the new work runs under the executor's new binding. The
session's `problem` names what changed and what to do:

| Session | `problem` ends with | What works |
| --- | --- | --- |
| `retained` or `failed` | `pull or remove it` | `sproozi pull ID`, `sproozi rm ID --cluster`. |
| Never started (`preparing`, the coordinator never received it) | `cancel it` | `sproozi cancel ID --cluster`. |
| Started and not settled, after an instructions change | `cancel it`, or `stop or cancel it` for an interactive session | Its ends still check the visit against the instructions it started under. |
| Started and not settled, after another change | `to end it, restore the previous <harness, placement name or template>, end the session, then change it again` | Nothing ends it under the new value: the placement refuses its visit (`conflict` for a template, `invalid_request` for a harness), and the executor has no placement under the old name. |

`cancelled`, `exporting` and `pulled` sessions have nothing to end and no
such problem. To avoid the last row, stop or cancel every running session
before changing the binding. A different `principal` is still refused: the
executor does not start while its catalogue holds another principal's
sessions.

## Interactive sessions

The executor owns the sessions it starts, tasks and interactive sessions alike
([ADR 0057](../adr/0057-the-remote-executor-owns-its-sessions-through-the-coordinator.md)).
An interactive session runs until its owner stops it; nothing waits for a
task to complete. Only the home principal (the `sproozi-cli` identity above)
starts one, cancels it, or takes the owner actions below. The work token that
Hermes holds keeps tasks only: these requests answer it `403`, and its MCP tool
`sproozi_run` offers no mode or upload. A Codex executor and a Claude Code
executor (`"harness": "claude-code"`) each run tasks and interactive
sessions; a Claude Code task's result is Claude's final reply. A
submission for another harness than the executor's answers `unsupported`.
Codex and Claude Code on one cluster are two executors, one per namespace
([example](../../examples/portable-workflows/kubernetes/claude/kustomization.yaml)).

Owner requests are `POST` to `/work/ACTION` with a JSON body, over the same
TLS connection as the placement protocol, and answer JSON: the session's
status, or `{"error":"CODE"}` with the codes and HTTP statuses
[above](#placement-outcomes) (`turn_pending` excepted), or one of the codes
of a [full executor](#retention).

| Action | Body | Answer |
| --- | --- | --- |
| `run` | A submission with `"mode":"interactive"` and no `task`. | The session. It starts in the background: `preparing`, then `active`. |
| `stop` | `id`, `operationId` | The session after a graceful stop that waits for the current turn: `retained`, or `failed` when the agent exited with a failure. `stopping`, with a `problem` that says what it waits for, while it still waits; repeat the request with the same operation, or `cancel`. |
| `resume` | `id`, `operationId`, optional `maxDuration` | The session with a new execution (`executionId`) that continues from the last checkpoint, or from the starting workspace when it stopped before any conversation. |
| `attach` | One line `{"id":"..."}`, then terminal frames | A stream of terminal frames (below). |
| `remote-on`, `remote-wait`, `remote-off` | `id` | `state`, and `reason`, `link` or `pairing`: where the session's [remote control](#remote-control) stands. While it is `connecting`, ask again with `remote-wait`, which never switches on what was switched off since. |
| `remove` | `id`, optional `pullFinished` | `{"id":"..."}` once the executor keeps nothing of the session ([removing sessions](#removing-sessions)). Tasks too. |
| `cancel`, `recover`, `info`, `list` | as for tasks | as for tasks |

Each `operationId` is a UUID the caller keeps for retries: repeating a `stop`
or `resume` with the same operation, also after the executor restarts, returns
the same result and never stops or starts twice. An operation belongs to one
action and one execution, and the submission's `requestId` is not one; reusing
either answers `conflict`.

`resume` answers `conflict` for a session that is running, stopping, being
pulled, pulled or cancelled, and `unsupported` for a task, which takes no
`stop`, `resume` or `attach`. The new execution has the executor's full
allowance and its own deadline: `maxDuration` is `none` or a Go duration, and
empty keeps the submission's choice. The executor's `maxDuration` caps it, so
`none` needs an executor without one; a choice beyond the cap answers
`denied`.

An interactive session does not recover by itself. When the executor cannot
prove a stop or seal usage, the session stays `unknown-stop` or
`unknown-usage`, after a restart too, until `recover` retries it once.

A stop's last fixed command ends the sandbox's checkpoint helper. When that
command's reply is lost, the executor reads the Pod for up to 15 seconds,
since the kubelet reports a container's end about a second late. If the Pod
shows the helper's container terminated with code 0, or the Pod is gone, the
stop is complete, and the executor logs `Treated the finish of the checkpoint
helper in Pod NAMESPACE/NAME as done, because …` with the lost command's
error ([ADR 0068](../adr/0068-a-lost-finish-is-proven-by-the-helpers-end.md)).
Otherwise the session stays `unknown-stop`, and `recover` (or, for a task,
the executor's next retry) completes it once the helper has ended, whatever
its exit code. The wait comes out of the stop's own time: the exit sweep
gives one session 30 seconds for the check and the whole stop, and a stop
that runs out of time stays unproven. While it waits, other commands on the
same session wait too. A failed fixed command's error in the executor's log
names the command, its container and what the exec reported, such as
`placement: fixed command unavailable: checkpoint finish in container
checkpoint: command terminated with exit code 137`, on one line of at most
512 bytes. It never includes the exec request or its URL, which carries the
command's arguments, or the command's output: a failed exec request is
reported as `Post request: ` and the connection's error. Text the API server,
kubelet or container runtime returned is kept as it comes.

### Starting from an approved repository or an upload

A submission names an approved `repository` or `project`, as a task does, and
starts from its snapshot, from `workspaceFrom`, or from an uploaded
`workspace`: a captured workspace archive, base64 in JSON, of at most the
executor's `maxCheckpointBytes`. The repository or project still sets the
session's association, allowances and reference. A repository approved only
by URL starts an empty workspace; the agent fetches it when asked. The
upload is home-only, interactive-only, and excludes `workspaceFrom`.

The executor validates an upload before it keeps anything, as a placement
validates a workspace that moves to it: it reads the archive's manifest and
entries, then restores it in private scratch space within the byte limit and
five minutes, which checks every Git object, the index and each file and
installs no Git configuration, hooks or credentials. A malformed or truncated
archive, a symbolic link or any entry other than a regular file, an
unsupported Git layout, or a body over the limit answers `invalid_request`.
The `run` body bound grows by the upload's base64 size for the home principal
only. The executor keeps the upload privately until the session's first
execution holds it, and then deletes it. Replaying the submission with the
same upload returns the same session.

### Attaching

`attach` names the session only: the executor finds its active visit itself,
so the caller never sends a launch or incarnation, and attaching works before
the agent's first conversation exists. The body is the JSON line `{"id":"..."}`
followed by [terminal frames](native-control.md#terminal-attachment), one JSON
object per line: `write` with base64 `data`, or `resize` with `rows` and
`columns`. Any other frame ends the attachment. The answer streams the
terminal's output frames until either side ends, or the execution's deadline;
a failed attachment ends with `{"op":"attach","error":"attachment unavailable"}`.
Input is bounded at 8 MiB and output at 64 MiB per attachment, so reconnect
before either. Ending an attachment never stops the session.

`attach` answers `conflict` before streaming when the session is not
`active`, and `unsupported` when the server cannot stream both ways.

### Remote control

An executor doesn't offer [remote
control](session-commands.md#remote-control) unless its configuration says so:

```json
"remoteControl": true
```

Then the people who may use the executor can switch it on for an interactive
session that they run there, with `sproozi remote ID --cluster`. Before you set
it, read [what it
allows](security-hardening.md#remote-control-lets-others-prompt-the-agent), and
update these parts to 0.4.0 or later, in this order:

1. The gateway and the controller, with the release's [install
   overlay](../guides/install-kubernetes.md#upgrade). Until then sessions run as
   before, but without remote control and the
   [`account` permission](#permissions).
2. The executor. Do this before the agent image: an executor before 0.4.0
   stops a session with a helper command (`capture-stopped`) that a 0.4.0 image
   no longer has, so every stop it makes in an updated image fails. A 0.4.0
   executor stops a session in an older image with that image's own command,
   and keeps only the open chat; it refuses to start or resume a session there
   until the image is updated.
3. The agent image, the AgentRuntime's `image` (the release's native image or
   your own build of it). An older one refuses to start a session that could
   have remote control.

- It needs a harness that supports it and its own sign-in: an AgentRuntime with
  [`clientConfig.signIn`](agentruntime.md#harness-sign-in), and the gateway in
  [workload mode](../guides/model-provider-auth.md).
- Restart the executor to apply the change. Sessions that already run keep the
  setting they started with; stop and resume them to change it. A Codex
  session also needs `--remote` when it starts or resumes.
- The gateway serves the harness's remote-control requests only while the
  session's registration says that it is on. It reads the registration on each
  request. Taking the setting away and restarting the executor doesn't switch
  off a session that has it on; `sproozi remote ID --cluster --off`, or a stop,
  does.
- The gateway's audit log has one record for each such request, with service
  `remote-control` and the method, path and status. A pairing code isn't in
  it.
- A Codex session that was launched with `--remote` has a Pod host name made
  from its repository and session ID, because Codex gives its vendor that name.

### Permissions

`permissions` says what a harness that uses a person's own sign-in may do with
that account beyond the model. Each permission is `allow` or `deny`:

| Permission | Omitted | What it allows |
| --- | --- | --- |
| `account` | `allow` | The agent can read the person's files, plan usage and account settings, as it can outside Sproozi. It doesn't cover connectors, other sessions, or anything that sends or changes something. |

To limit the agent to the model, its sign-in and remote control, set:

```json
"permissions": {"account": "deny"}
```

- The executor refuses a name or a value that it doesn't know.
- Restart the executor to apply the change. Sessions that already run keep the
  setting they started with; stop and resume them to change it.
- Signing out is part of the sign-in, so `deny` doesn't block it.
- It has no effect on a harness whose key or token the gateway holds.

### Retention

`retainedBytes` bounds what the executor keeps under `directory/work` and
`directory/sessions`; 1024 bounds its sessions. Only admitting new work
checks them: a submission (`run`, with or without an upload) and a `resume`.
Admission reserves what the work may still come to keep, `maxCheckpointBytes`
each: a submission its input workspace and its checkpoint, a resume its
checkpoint, since it starts from one the executor already keeps. It is
refused while what is kept, plus the reservations of every session not yet
`retained`, `failed`, `cancelled`, `exporting` or `pulled` (two for one whose
first visit has not started, one after), plus its own, would exceed
`retainedBytes`. A running interactive session therefore reserves a
checkpoint until it stops. A stop, a cancellation and a task's completion are
never refused for space: what they keep was reserved, and refusing them would
lose work.

Admission fails closed when it cannot check the bound. A session whose
record (`directory/work`) or journal (`directory/sessions`) is there but cannot
be read is not taken to reserve nothing: the submission or resume is refused
as `unavailable`, and nothing changed. The causes are a file the executor
cannot open or read (wrong owner, permission bits that allow group or other
access, I/O errors, too many open files), a file that is not a regular file
(a directory, a symbolic link), a file over its size bound, and a coordinator
that is closed. The executor's log names the work session:
`Could not determine reserved storage for work session <id>`. Restore the
file's owner and mode (private to the executor's user) or the storage, then
repeat the request. `remove` cannot clear such a session: it reads the record
and journal first and fails the same way.

These reserve nothing and do not refuse: a session removed while admission
counts, and a record or journal that reads but is not valid (it does not
parse, has trailing data, names another session or, for a journal, another
execution, or fails its checks). Nothing
can commit a checkpoint for such a session.

Outside the bound: removal marks (below), and scratch space. Validating an
upload before admission, and capturing a revision or an empty workspace for
a task after it, each write up to `maxCheckpointBytes` under
`directory/work` and delete it when done; a concurrent admission counts that
as kept, but the volume may briefly hold that much beyond `retainedBytes`.

At the smallest `retainedBytes`, twice `maxCheckpointBytes`, a submission is
admitted only when the executor keeps nothing, so it keeps one session, and a
resume only when that session's workspace, checkpoint and metadata fit in one
`maxCheckpointBytes`: a larger session can be removed but not resumed there.

| Code | HTTP status | Meaning |
| --- | --- | --- |
| `sessions_full` | 507 | The executor keeps 1024 sessions. Remove some, then retry. |
| `retention_full` | 507 | What the executor keeps and has reserved leaves no room for this submission or resume. Remove sessions, stop running ones, or raise `retainedBytes`, then retry. |
| `executions_full` | 507 | A `resume` of a session that has had 256 executions. Pull it, or start new work. |
| `operations_full` | 507 | A `stop` or `resume` of a session with 1024 bound operations. Cancel it, or pull it once stopped. |

Nothing changed when any of these answers, and repeating the request does
not help until something changes. Hermes reads the same text from
`sproozi_run`. A Sproozi older than these codes reports them as
`unavailable`.

A `stop` answers `dialog_open` (409) when the agent shows a dialog or a question
that only its person can end
([stopping a session](session-commands.md#stopping-removing-and-recovering)).
Nothing changed, and the session runs on.

### Removing sessions

`remove` deletes a session the executor no longer needs: its record, its
executions' journals, and the workspaces, checkpoints and profiles no other
session names. Profiles the placement keeps by digest stay. Only the home
principal removes; the work token gets `403`. The body is `id`, the
session's, and `pullFinished`, which a pulled session needs. Removal does
not check the session's Project: a session of a Project that no longer
admits this executor is removed like any other, although `list` leaves it
out and `info` answers `denied`, so its ID is the one `list` showed before.

| Phase | `remove` |
| --- | --- |
| `retained`, `failed`, `cancelled` | Removed. |
| `pulled` | Removed when `pullFinished` is `true`, otherwise `conflict`. Once removed, the executor answers neither `info` nor `claim` for it, so a home whose claim reply was lost could never finish its pull. `sproozi rm ID --cluster` sends it only after this machine's service reports the session as its own. |
| `preparing`, `activating`, `active`, `stopping` | `conflict`: wait for it to start or finish, or cancel it; an interactive session can also be stopped. A task is `active` while its turn runs and `stopping` only while its answer is recorded. |
| `unknown-stop`, `unknown-usage`, `cancelling` | `conflict`: `recover` it first. |
| `exporting` | `conflict`: finish the pull first. A pull not yet claimed is replaced by a `begin` with another operation, so a pull whose machine no longer holds it is started again with `sproozi pull ID`. Only the latest operation claims it, and once claimed the session is never pulled again. |
| Any, while a session whose first visit has not started names it in `workspaceFrom` | `conflict`: that session's start reads this one's checkpoint. Wait for it to start, or cancel it. |
| A version 1 record (`retained`, `cancelled`, `pulled`) | Removed with the checkpoint it kept, `pulled` with `pullFinished`; `exporting` answers `conflict`. |

A removed session leaves a mark of about 50 bytes, outside `retainedBytes`
and the session count, so its ID never starts again: a `run` that repeats its
`requestId` answers `conflict`. A `run` whose `workspaceFrom` names it answers
`invalid_request`, also when the removal lands while the `run` is still
reading it; a `run` the executor kept before the removal began keeps the
source instead (the `workspaceFrom` row above). Removing it again answers
`{"id":"..."}`. An ID the executor never held answers `invalid_request`, and
so does every other command on a removed session (`info`, `recover`, `stop`,
`resume`, `cancel`, `attach`, `begin`, `claim`); `list` leaves it out. A
command that reads the session after its removal began answers the same,
whatever it read before. One whose last read of the session came before the
removal answers from that read: `recover` of a `retained` session that is
then removed returns it `retained`. If the executor cannot check a session's
mark, for example because its catalogue directory cannot be read, the
command answers `unavailable` rather than treating the session as removed or
kept.

A `resume` interrupted after the executor created its execution and before
it recorded it, then run again with a new operation, leaves an execution the
session never recorded. Removal cancels each such execution, which ends any
visit it has, and removes it with the session. If that cancellation fails,
the session is kept; repeat the removal.

Removal does not wait for other sessions: it takes only the removed
session's executions, and waits at most five seconds for an operation on one
of them before it answers `unavailable`; repeat it. The mark is written
first, then the journals and the record go, and the mark shrinks last; after
a crash the executor finishes the removal before it starts any session. A
removal it cannot finish is logged (`Could not finish removing work session
ID`) and the executor starts anyway; the session is not listed or run, and
`remove` retries it. A pulled session can be removed only while the machine
that pulled it still holds it: remove the cluster's record first.

### Agents that exit by themselves

Every 15 seconds the executor checks each active interactive session's Pod.
When the agent's native container has ended, the executor stops the session
through the ordinary stop, which reads the
[exit report](native-control.md#exit-reports) and saves the session's files and
conversation as they were, with every managed harness, also in the middle of a
turn. When the capture helper refuses the conversation, the session keeps its
files with the conversation as last saved, and the executor logs the
discard. A capture that fails otherwise fails the stop and leaves the
session stopping: the sweep acts only on active sessions, so
`sproozi stop ID --cluster` or `sproozi recover ID --cluster` retries it.
With a runtime image older than the helper's result codes, a refused
conversation fails the stop on every such retry instead, as before; update
the image, or `cancel` the session
([what a stopped visit keeps](native-control.md#what-a-stopped-visit-keeps)).
The session then shows `failed` with its `exit` (code, cause
and last output lines) for a nonzero exit, or `retained`. An `attach` to such
a session stops it the same way and answers `conflict`. The executor needs
`get` on `pods/log` in `sproozi-agents` to read the report.

## What the executor publishes

One cluster executor per namespace. The administrator provides:

| Object | Name | Content |
| --- | --- | --- |
| Service | any, labelled `sproozi.com/remote-executor: "true"` | A port named `https` targeting the executor. |
| ConfigMap | `sproozi-remote-executor` | `ca.crt`: the CA that issued the executor's serving certificate. Created with `immutable: true`. |
| Serving certificate | in the executor's own Secret | Covers `SERVICE.NAMESPACE.svc`. |
| ClusterRoleBinding | any | Binds the executor's ServiceAccount to `system:auth-delegator`, for TokenReview and SubjectAccessReview. |

The label, the ConfigMap and the RBAC resource say "remote" because they were
named before `--cluster` was. They keep those names so that deployed executors
and older CLIs still find each other.

See [the executor setup](../../cmd/session-profile/README.md#create-private-configuration).
The executor accepts a caller as its home principal when a TokenReview
authenticates the bearer token for the audience `sproozi-remote-executor` and a
SubjectAccessReview allows `use` on
`remoteexecutors.sproozi.com`, named by the executor's `placementName`, in its
`namespace`. Removing the RoleBinding revokes access on the next request. The
[retained-work example](../../examples/portable-workflows/kubernetes/owner.yaml)
carries the Service label and the binding. Publish the CA from its file as an
immutable ConfigMap. The executor may update other ConfigMaps in its namespace,
so immutability is what stops it replacing the CA the CLI trusts for it:

```sh
{ kubectl -n sproozi-sessions create configmap sproozi-remote-executor \
    --from-file=ca.crt=/path/to/executor-ca.crt --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -
```

To replace the CA, delete the ConfigMap and create it again the same way.

The executor describes itself on request: its placement name, harness and
`maxCheckpointBytes`. The placement name is the executor's name in session rows
and commands, whatever the context is called. Its checkpoint limit can be higher
or lower than the service's `local.maxCheckpointBytes`. A session larger than
the executor's limit is refused when it is moved there, and stays on this
machine: `the session holds N MiB, but the cluster executor accepts at most M
MiB (its maxCheckpointBytes)`. One larger than this machine's limit still
starts, stops and lists in the cluster; `pull` refuses it and changes nothing
there. An executor before 0.4.0 doesn't say how large a session is, so `pull`
from one with a higher limit than this machine's is refused whatever the size.
`move --local` stops a larger session with its work kept on this machine. Raise
`local.maxCheckpointBytes`, then pull or resume it.

`maxCheckpointBytes` bounds the saved file, after compression. An executor
accepts up to 256 MiB, but one that also runs [remote
work](../guides/retained-work-kubernetes.md) (its configuration names
repositories or projects, with a work token) accepts at most 64 MiB, and
refuses to start with more. What a save holds,
unpacked, is at most the AgentRuntime's workspace `sizeLimit`, or 4 GiB when that is larger, which a restore
fills: a stop leaves out what doesn't fit either bound and names it. A session
that holds more than a cluster's volume can't be resumed or moved there: the
executor refuses it with `it needs N MiB of room once restored, more than the M
MiB of the cluster's sandbox workspace`, naming `ephemeralWorkspace.sizeLimit`, and
it stays stopped with its save, which `sproozi resume ID` continues on this machine.

A session moved to an executor before 0.4.0 runs there without remote control.
It can have it again once it moves on.

Such an executor also can't continue a Codex chat that began without the
executor's `instructions`: one started from an app, or under instructions that
have changed since. The move stops the session first, because only then can its
chat be read. It is then refused and the session stays on this machine,
stopped with its work kept: `its conversation was started from an app or under
other instructions, and the cluster's executor is older than 0.4.0, which can't
continue it`. Resume it there, or update the executor and move it again.

## The CLI's ServiceAccount

`config/cli-access`, released as `sproozi-release/cli-access/`, holds the CLI's
identity in the executor's namespace. Apply it there with the rest of your
manifests. It targets `sproozi-sessions`, the example executor's namespace: the
checkout's `kustomization.yaml` sets it, and the release's `cli-access.yaml`
is rendered with it. An overlay with its own `namespace` changes it. Never apply it in `sproozi-system`:
there `pods/portforward` would reach the gateway and controller.

| Object | Name | Purpose |
| --- | --- | --- |
| ServiceAccount | `sproozi-cli` | The CLI and the service's identity. |
| Role, RoleBinding | `sproozi-cli` | Exactly the permissions below. |
| Secret | `sproozi-cli-token` | A long-lived token Kubernetes fills for `sproozi-cli`. |

| API group | Resource | Verbs | Why |
| --- | --- | --- | --- |
| core | `services` | `list` | Find the Service labelled `sproozi.com/remote-executor=true`. |
| `discovery.k8s.io` | `endpointslices` | `list` | Find a ready executor Pod. |
| core | `pods/portforward` | `create` | Open the TLS tunnel to that Pod. |
| core | `configmaps` named `sproozi-remote-executor` | `get` | Trust the executor's certificate. |
| core | `serviceaccounts/token` named `sproozi-cli` | `create` | Mint the short-lived, audience-bound token the executor accepts. It is a token for the same identity, so it grants nothing new. |
| `sproozi.com` | `remoteexecutors` | `use` | Act as the executor's home principal. No such API resource exists; the executor checks the rule with a SubjectAccessReview. Add `resourceNames` with a placement name to allow one executor only. |

`pods/portforward` covers every Pod in the namespace. A dedicated namespace for
the executor keeps the grant to the executor alone.

## Create the sproozi context

With an administrator context for the cluster, apply the CLI access and wait
for Kubernetes to fill the token:

```sh
NS=sproozi-sessions
kubectl apply -k sproozi-release/cli-access      # or config/cli-access from a checkout
kubectl -n "$NS" wait --for=jsonpath='{.data.token}' secret/sproozi-cli-token
TOKEN=$(kubectl -n "$NS" get secret sproozi-cli-token -o jsonpath='{.data.token}' | base64 -d)
```

Write the `sproozi` context into your kubeconfig, reusing the administrator
context's cluster entry:

```sh
CLUSTER=$(kubectl config view --minify -o jsonpath='{.clusters[0].name}')
kubectl config set-credentials sproozi-cli --token="$TOKEN"
kubectl config set-context sproozi --cluster="$CLUSTER" --user=sproozi-cli --namespace="$NS"
kubectl --context sproozi auth can-i create pods --subresource=portforward
```

The last command prints `yes`. To keep the context in its own file instead,
for example to pass it as `--context PATH`, add `--kubeconfig FILE` to the
`config` commands, first copying the cluster entry with
`kubectl --kubeconfig FILE config set-cluster NAME --server=URL --certificate-authority=CA_FILE --embed-certs`,
then run `kubectl --kubeconfig FILE config use-context sproozi` and
`chmod 600 FILE`.

To rotate the token, delete the Secret, re-apply `cli-access`, and run the
`set-credentials` command again with the new token. The service picks it up on its
next connection.
