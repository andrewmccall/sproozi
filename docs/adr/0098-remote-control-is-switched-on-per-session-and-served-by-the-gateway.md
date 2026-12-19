# 0098: Remote control is switched on per session and served by the gateway

Status: accepted
Date: 2026-12-19

## Problem and constraints

Agent vendors let a person follow and prompt a running session from a phone or
a browser. The harness connects out to its vendor, which relays the person's
prompts. People want this for sessions that Sproozi runs.

[ADR 0097](0097-cluster-says-where-remote-says-who-controls.md) reserved the
word remote for it. The constraints are:

- The gateway refuses every request that it doesn't know, and these are new
  ones. They also let someone outside the sandbox give the agent work.
- Vendors accept only the harness's own sign-in, not a key or a setup token.
- The sandbox is untrusted. It can ask the gateway for anything at any time.
- A person may have typed half a prompt, or a dialog may be open, when remote
  control is switched on.
- Detach, stop, checkpoint, resume and move must keep working.

## Decision

- **The person switches it on for each session.** `sproozi run --remote`,
  `sproozi resume --remote` and `sproozi remote [ID]` do. They wait until the
  harness has connected, print the vendor's link and return. `--off` switches
  it off. A task never has it, because nobody watches a task.
- **An administrator decides for a cluster.** The cluster executor's
  `remoteControl` setting is off by default. The local service offers it,
  because the person who runs it is its administrator.
- **The switch is one value in trusted state.** Docker's grant record and
  Kubernetes' registration each hold it for one visit. The gateway reads it on
  each request and once a second while a stream is open, and an unreadable
  state means off. Nothing in the sandbox can set it. It can be set only while
  the visit is active.
- **Switching off doesn't depend on the sandbox.** The harness is asked to
  disconnect first, because it ends the session in the vendor's list with a
  request that a closed gateway refuses. It has two seconds. Then the gateway
  closes, also when the harness didn't answer or the caller has gone. The
  gateway also closes when switching on is reported as failed.
- **The gateway serves only recorded requests.** Each provider lists the exact
  methods, paths and query parameters that the pinned client uses. The vendor
  serves more on some of these paths: Claude Code's
  strings suggest that the one that creates a remote session can also start work
  in an environment on another of the person's machines. So where a body
  can widen what the sandbox reaches (create, register, archive and open
  again), the gateway writes it again from the members it knows. It refuses any
  other member, a member named twice and anything after the object. Strings are
  bounded, and what can be fixed is fixed. A refusal has a status of its own, so
  that the command can say that the client may have changed.
- **What the harness reports passes with any members.** Events, deliveries,
  state, presence and heartbeats go to the remote session of their path. The
  gateway requires one whole JSON object within its size limit, and refuses one
  that names an environment or another session. It lets other members through:
  it doesn't check the conversation inside them either, and a member that the
  vendor adds would otherwise break a running session without a word.
  The gateway forwards the
  harness's own sign-in, or the token that the vendor issued for the remote
  session, and never a credential that the gateway holds. It logs the method,
  path and status. These requests use no model budget.
- **The person's own account works as it does on their machine.** A session
  that uses a person's own sign-in is allowed the requests that its pinned
  client makes to that person's account. Being able to use something across
  sessions matters more here than keeping sessions apart. Each request is still
  an exact route, not a pattern over the vendor's API, and one is added when a
  pinned client is seen to need it. The first is the download of an attachment
  that the app stored apart from its prompt: up to 32 MiB, streamed, and
  without following a redirect. The client makes it only under remote control,
  so it needs the switch too. The second is the read of the plan's usage, which
  Claude Code's `/usage` shows in any session.
- **One setting turns that off.** `accountAccess` covers every harness. It is
  allowed when omitted. The local service reads it from `config.json`; a
  cluster executor reads it from its configuration and records it with each
  session. Off leaves the model, the sign-in and remote control itself.
- **Some requests are refused whatever the setting.** They start work on
  another machine or in the cloud, send prompts to other sessions, change the
  account, its billing or what it shares, or create keys or other credentials.
- **Two reads are served before the switch.** Claude Code reads its account's
  profile and roles when it starts, and has no remote-control command without
  them. The gateway serves these reads to every session that could be switched
  on. Otherwise switching on would need a restart.
- **The supervisor operates the harness's own command.** It types the command
  into the harness's terminal, as a person would. It waits until nobody has
  typed for two seconds, holds attached keys back while it types, puts a draft
  aside and waits until it is back, and types nothing while a dialog is open.
  It looks for a dialog again, and for the command in the harness's own menu,
  immediately before it presses Enter. Claude Code lists its commands as it
  starts, without remote control when its account's profile comes later. The
  supervisor waits for the profile and then, between turns, types
  `/reload-skills` once, which lists them again. When the harness isn't
  signed in, the supervisor waits for the sign-in and then connects.
- **A stop switches it off first.** The switch goes off before the stop waits
  for the turn, so no new prompt can arrive. A prompt from the phone that
  already runs is an ordinary turn, and the stop waits for it. If that stop
  times out, remote control stays off.
- **A resumed or moved session starts with it off.** The new visit is a new
  grant, perhaps on a machine whose administrator doesn't offer it. `resume
  --remote` or `sproozi remote ID` switches it on again.
- **A resumed conversation continues its remote session.** The vendor's list
  keeps one entry. Claude Code saves its remote session and account with the
  conversation. It asks the vendor to open that session again when the same
  account is signed in, and the gateway serves that request. If it is refused,
  Claude Code starts a new entry and withholds the earlier messages. A stop
  closes the gateway first, so it doesn't archive the remote session; the
  vendor shows it as disconnected. `--off` does archive it, and switching on
  again makes a new entry. Sproozi never writes or changes the saved account:
  under another account Claude Code withholds the earlier messages, rightly.
- **The link stays out of commits.** Claude Code tells its model to add the
  remote session's link to commit messages and pull requests. Its setting
  `attribution.sessionUrl` turns that off, and each managed launch sets it.
- **Links are checked.** The sandbox reports the link, so each registry entry
  has the exact form of its vendor's address. The placement and the command
  refuse any other. A failure is one of a fixed list of reasons, which the
  command words itself. No text from the sandbox is printed.
- **The vendor's list shows a recognisable name**: the repository and the
  first eight characters of the session's ID. It is fixed at launch, and a
  session launched without one can't be switched on. Only a harness with remote
  control gets one.

A harness adds remote control with three things: a `Remote` fact in the
harness registry, a route list for its provider, and a `remoteAdapter` in the
supervisor. Guard tests require all three together.

## Alternatives

- **Claude Code's `--remote-control` startup flag.** It needs no typing. But it
  connects only when the sign-in is already stored, and it can't serve a
  session that already runs. One way that covers every case is simpler than
  two.
- **Restart the harness to switch it on.** The harness would start with the
  right settings and no reads would be served early. But it ends the turn that
  runs and loses the draft, and a person asks for remote control most often in
  the middle of work.
- **Ask the harness to disconnect, without a gateway switch.** Less state. But
  the sandbox would decide whether `--off` works.
- **Allow the vendor's remote-control paths to every session.** No switch at
  all. But any misled agent could then open itself to prompts from outside.
- **Refuse the person's files and other account requests by default.** A misled
  agent would reach less. But attachments from the phone would fail, and later
  account features with them, until the person found a setting.
- **A setting for each kind of request.** Finer control, but each new route
  would need a decision from every person.
- **Keep it on across resume and move.** One command less. But it would open a
  session again without the person asking, and a destination cluster might not
  offer it.
- **Open the harness's sign-in link on the person's machine.** The sandbox
  chooses that address, so each vendor's forms would have to be checked. The
  terminal already shows the link. Left out.

## Tradeoffs and consequences

- While it is on, the conversation goes to the vendor's remote-control service
  as well as its model API. Anyone who is signed in to the same account can
  prompt the agent, within the session's policy.
- The agent's code can read the profile and roles of the account it is signed
  in to, which hold the email address and the organisation's name. It could
  already use that account's sign-in for model calls.
- A sandbox can make the recorded requests itself while the switch is on, and
  so talk to the remote-control service in its own words. The sign-in already
  gives it a channel to the same vendor through the model API.
- Those requests can name another remote session of the same account, when the
  sandbox knows its ID. IDs aren't secret: Claude Code writes them into commit
  messages outside Sproozi. By the requests that the gateway serves, a sandbox
  could then register as that session's worker, which may disconnect the machine
  that runs it; receive its prompts, and earlier ones if the vendor sends them
  again; read its record and its worker's reported state; post false events that
  the person sees in the app; and archive or open it. The gateway serves none
  of the app's own requests, so none sends a prompt to another session, lists
  the sessions or reads a session's answers. Whether the vendor accepts each of
  these, and whether it ever passes a worker's events on to a later worker, is
  not known: it was not tried.
- A sandbox can read any file of the account whose ID it knows while the switch
  is on, because the gateway can't tell whether a prompt named that file. It
  can't list the files. With `accountAccess` off, Claude Code gives the model
  the text and a note that the attachment didn't arrive.
- The vendor was not asked whether it redirects a download to another host. If
  it does, the attachment doesn't arrive, and that host needs a route of its
  own.
- When a resumed conversation connects again, Claude Code doesn't say which
  events it has seen. Two things keep a prompt from running twice: Claude Code reports
  each prompt to the vendor as processed, and it skips a prompt whose ID its
  conversation already has. A conversation whose earlier messages were
  withheld has only the first. If a stop closes the gateway before the report
  and the vendor sends the prompt again, that conversation runs it again.
- The gateway ends the event stream at the model call deadline, 20 minutes by
  default, and Claude Code opens it again about a second later. Claude Code
  gives up after more than 72 drops in 24 hours, but doesn't count a stream
  that it can open again at once: the pinned client did so 160 times in five
  minutes and stayed connected. So the stream needs no longer bound. Within one
  run it asks to go on after the last event it had, in the query and again in a
  header. The gateway takes only a positive number and writes the header from
  it. A sandbox can still ask for an earlier event of its own choice.
- A sandbox can open another archived remote session of the same account while
  the switch is on, if it knows its ID. Claude Code writes IDs into commit
  messages, so they aren't secret. The entry then shows in the vendor's list
  again.
- The gateway can't tell which remote session belongs to a conversation. Only
  the sandbox reports the ID, and the gateway on Kubernetes has no permission to
  record what it saw created. Recording it would also need state that follows
  the session through a resume and a move. Remembering only what one gateway
  process saw created was left out: a resumed conversation names an older
  session, and after a restart the gateway would know none, so it would have to
  let unknown IDs through, and a hostile sandbox would name one.
- The supervisor depends on words in the harness's terminal, such as Claude
  Code's menu. A new client version can change them. Then switching on fails
  with a reason and the session keeps running. `TestStockClaudeRemoteControl`
  runs the pinned client against a fake service and fails first.
- A person who attaches while the supervisor types waits for up to a few
  seconds for their keys.
- A local service with this change can't move a session whose harness has
  remote control to an older executor, because its launch has a new field.
  Update the executor first. Other harnesses' launches don't have the field.

## Revisit conditions

- A vendor offers a supported interface for switching remote control on, which
  would replace the typing.
- A pinned client makes other requests for it, or needs none at its start.
- People ask for it to stay on across a resume.
- A vendor accepts a credential that the gateway can hold.
- A vendor offers a credential limited to one remote session. The sandbox would
  then no longer reach the account's others.

## Links

- [Remote control guide](../guides/remote-control.md),
  [session commands](../reference/session-commands.md#remote-control),
  [cluster executors](../reference/cluster-executors.md#remote-control) and
  [security hardening](../reference/security-hardening.md#remote-control-lets-others-prompt-the-agent)
- `internal/harness/remote_control.go`,
  `internal/endpoints/model/remote_control.go`,
  `cmd/native-session/remote.go`, `cmd/sproozi/remote_control.go`
- Builds on [ADR 0047](0047-harnesses-sign-in-to-their-own-model-providers.md),
  [ADR 0035](0035-bounded-graceful-stops-and-settled-input.md) and
  [ADR 0097](0097-cluster-says-where-remote-says-who-controls.md)
