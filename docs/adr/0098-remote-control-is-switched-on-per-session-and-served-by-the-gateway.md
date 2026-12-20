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
  harness has connected, print how to open it and return. `--off` switches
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
- **A session is served only its own harness's remote control.** The cluster's
  gateway serves every provider, and an agent can hold a sign-in for another
  one. So it compares the harness in the session's registration with the one that
  the provider's remote control belongs to, for every request and the WebSocket,
  and refuses a session whose registration names none. On Docker each session's
  gateway serves only its harness's provider.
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
- **Codex's requests are passed on field by field.** They act on the whole
  ChatGPT account, not on one session as Claude Code's paths do. Beside the
  WebSocket the gateway serves five: enrol a device, renew it, make a pairing
  code, ask whether it was used, and list the phones paired with one device. It
  refuses a body with an unknown field, a missing one or a
  value out of form, writes the body again itself, and sends only the headers
  that the pinned client sends. It passes on at most eight enrolments a visit,
  counted in each gateway process: an honest client needs one, and a shared
  count would need a store for little more safety. Only one that the vendor
  refused, or that never left, doesn't count, because a caller that hangs up
  can't undo what the vendor did. The device's name must
  be the session's own, so it can't pass for another machine. The requests with which an app lists,
  controls or removes devices, or unpairs a phone, are not served.
- **Codex gets one WebSocket.** Codex exchanges everything with a paired phone
  over one WebSocket to `chatgpt.com`. The gateway serves an upgrade only to
  that exact host and path, and only while the switch is on. It checks the
  switch before it dials, dials a fixed address over verified TLS, and answers
  the harness only after the vendor has accepted. One connection lasts at most
  as long as a model call and carries at most 256 MiB each way. Codex then
  connects again. Every other upgrade is still refused, including the one
  Codex tries for its model. The gateway can't read what the WebSocket
  carries: it logs the method, path and status.
- **The person's own account works as it does on their machine.** A session
  that uses a person's own sign-in is allowed the requests that its pinned
  client makes to that person's account. Being able to use something across
  sessions matters more here than keeping sessions apart. Each request is still
  an exact route, not a pattern over the vendor's API, and one is added when a
  pinned client is seen to need it. The first is the download of an attachment
  that the app stored apart from its prompt: up to 32 MiB, streamed, and
  without following a redirect. The client makes it only under remote control,
  so it needs the switch too. The second is the read of the plan's usage, for
  Claude Code's `/usage`. Codex's are the reads of its limits, its profile, its
  workspace's messages and what its conversations used. Every session is served
  these reads, with or without the switch.
- **Off cuts what has begun.** The gateway checks the switch and the permission
  when a request starts, again once its body has arrived, and every second while
  the vendor answers. So a request held back doesn't go through after `--off`.
- **A known sign-in value travels only in its own header.** Elsewhere in a
  request for remote control the gateway refuses it, as on other routes (ADR
  0047): a session at the vendor that belongs to someone else could otherwise
  collect it. It knows a value once the session used it in an `Authorization` or
  `X-Api-Key` header, until the gateway restarts.
- **Nobody waits for the sandbox.** The placement opens the gateway under the
  visit's lock and then asks the supervisor without it, for at most 20 seconds.
  A stop, a cancellation and the deadline go through meanwhile, and `--off` ends
  a request to switch on that still waits.
- **Off wins.** Switching it off ends every request to switch on that came before.
  A command that waits for the agent asks once to switch it on and then only asks
  whether it is on, which never switches on what someone switched off since. The
  command then ends and says so.
- **A person can see an open door.** The session's journal says that remote
  control is on before the gateway serves it, and until the gateway is known to
  refuse it. `sproozi status` and `sproozi ls` show that.
- **An older part is sent nothing that it would refuse.** Parts of v0.3.2 refuse
  a message with a field they don't know. What this adds only allows something,
  so each can go without. The name for remote control is left out of a launch for
  an older executor or agent image. The gateway's and the controller's fields
  are kept in an annotation of the registration, which older ones ignore. A field
  that a receiver can't do without is refused instead, with what to update.
- **An administrator sets permissions by name.** `permissions` holds `allow` or
  `deny` for each, for every harness, and refuses a name or value it doesn't
  know. There is one so far. `account` lets the agent read the person's files,
  plan usage and account settings, and is allowed when omitted. It covers no
  connector, no other session, and nothing that sends or changes something; a
  later permission can cover such a group without changing what `account` means.
  Denied, it leaves the model, the sign-in and remote control itself. Signing
  out revokes the sign-in, which is a change, so it is part of the sign-in and
  never depends on a permission. The local service reads the setting from
  `config.json`. A cluster executor reads it from its configuration and records
  the allowed names with each session. A name that is missing there is denied,
  so an old record never grants a permission that came later.
- **Some requests are refused whatever the setting.** They start work on
  another machine or in the cloud, send prompts to other sessions, change the
  account, its billing or what it shares, or create keys or other credentials.
- **Two reads are served before the switch.** Claude Code reads its account's
  profile and roles when it starts, and has no remote-control command without
  them. The gateway serves these reads to every session that could be switched
  on. Otherwise switching on would need a restart.
- **The supervisor operates Claude Code's own command.** It types the command
  into the harness's terminal, as a person would. It waits until nobody has
  typed for two seconds, holds attached keys back while it types, puts a draft
  aside and waits until it is back, and types nothing while a dialog is open.
  It looks for a dialog again, and for the command in the harness's own menu,
  immediately before it presses Enter. Claude Code lists its commands as it
  starts, without remote control when its account's profile comes later. The
  supervisor waits for the profile and then, between turns, types
  `/reload-skills` once, which lists them again. When the harness isn't
  signed in, the supervisor waits for the sign-in and then connects.
- **Codex runs as two processes when it is launched for remote control.** The
  supervisor starts `codex app-server` on a Unix socket in the sandbox that
  only the sandbox's user can open, and connects Codex's terminal to it. The
  phone and the terminal then share one conversation. The supervisor asks the
  app server over the same socket to connect or disconnect. Every other Codex
  session runs as before. So a Codex session that was started without
  `--remote` can't be switched on: stop it and resume it with `--remote`.
  The app server also gets Codex's `respect_system_proxy` setting: without it
  its WebSocket client refuses the gateway's `https` address on Docker.
  When either process ends, the visit ends and the other process is stopped.
- **Codex keeps full access inside the sandbox.** As in every other Codex
  session, the sandbox is the limit and Codex doesn't ask. Its terminal refuses
  the flags for that beside `--remote`, and any permission when it resumes a
  conversation there. So the app server has them as settings, which a
  conversation that a phone starts and a resumed one take too.
- **A workspace's managed configuration applies.** Codex reads what the
  administrator of a ChatGPT workspace set, as on the person's machine, and the
  gateway always serves that read for a ChatGPT sign-in. Sproozi's own settings
  win over a managed default, but not over a policy. Codex ends with its own
  message when the policy refuses full access or a local session. It drops an MCP
  server that the policy doesn't allow without a word, so the supervisor asks
  Codex for its servers before the launch and fails the session with a message
  when one of Sproozi's is off. It can ask only once Codex is signed in: after a
  sign-in inside the session, the next start checks. A policy that makes
  Codex ask before it acts isn't refused: Codex warns and asks the person.
- **A pairing code is made for the person who asks.** Codex has no link. A
  phone is paired once with a code from its vendor. `sproozi remote`, and
  `run` and `resume` with `--remote`, make a new code each time and print it
  with its expiry and a QR code. The code passes through the supervisor and
  the placement and isn't logged or stored. The command builds the QR code's
  address from a fixed prefix and a code in the registry's exact form.
- **A login keeps Codex's installation IDs.** The vendor lists a device for
  each installation ID, and a new home makes a new one. The login store
  ([ADR 0049](0049-named-logins-share-a-live-store.md)) holds at most 16 IDs.
  A session launched for remote control takes the first one that no running
  session holds, and locks it while its app server runs. It adds an ID only
  when all are in use. So a paired phone stays paired, and the vendor lists as
  many devices as the login had such sessions at once. Without a writable
  store or a lock, the session uses a new ID.
- **A failed command leaves it as it was.** Ctrl-C to a second `sproozi remote`,
  or a sandbox that doesn't answer it, must not cut off a phone that is
  connected. The command that opens the gateway owns that until another
  command learns that it is on. All its requests carry its ID, and the journal keeps that ID with the
  opening. If the command ends in an error, its opening is closed, also when an
  earlier request was answered with "connecting" or "not signed in". So a person
  who signs in after such a failure runs the command again. Leaving it open for
  the sign-in would save that step, but a script that sees the failure would take
  remote control to be off.
- **Nobody is told that it is off unless the gateway is closed.** The last line of
  a failed command comes from a request that closes or reads the switch, sent
  after the failure. A command that someone's `--off` ended waits for that to
  finish before it answers. `--off` goes on when its caller has gone. Whenever
  closing fails or nothing confirms it, the person reads that remote control may
  still be on, with the command for it. If the session's journal can't be read,
  Docker's placement closes the gateway from its own record. For a session that
  may run in a cluster, the person gets the way to find its run.
- **A stop switches it off first.** The switch goes off before the stop waits
  for the turn, so no new prompt can arrive. Before that, the stop asks the
  sandbox whether a dialog waits for the person ([ADR
  0099](0099-a-stop-waits-only-for-evidence-of-unfinished-work.md)), and a refusal leaves
  the session as it was. A sandbox that doesn't answer delays the stop for up to
  10 seconds, and the gateway serves remote control meanwhile. `--off` and
  `sproozi cancel` ask no such question. A prompt from the phone that
  already runs is an ordinary turn, and the stop waits for it. If that stop
  times out, remote control stays off.
- **A resumed or moved session starts with it off.** The new visit is a new
  grant, perhaps on a machine whose administrator doesn't offer it. `resume
  --remote` or `sproozi remote ID` switches it on again. The same holds for a
  session that its deadline or its person ended: its work is saved as for any
  other ([ADR 0101](0101-a-deadline-saves-the-work-as-it-was.md)).
- **A resumed conversation continues its remote session.** The vendor's list
  keeps one entry. Claude Code saves its remote session and account with the
  conversation. It asks the vendor to open that session again when the same
  account is signed in, and the gateway serves that request. If it is refused,
  Claude Code starts a new entry and withholds the earlier messages. A stop
  closes the gateway first, so it doesn't archive the remote session; the
  vendor shows it as disconnected. `--off` does archive it, and switching on
  again makes a new entry. Sproozi never writes or changes the saved account:
  under another account Claude Code withholds the earlier messages, rightly.
- **Codex supplies the approved instructions itself** (2026-12-20). The app
  sends instructions of its own when it starts a conversation, and they replace
  the ones that Sproozi gives the app server. So the supervisor writes
  `additional_developer_instructions`, and nothing else, to a file that the image
  links from `/etc/codex/requirements.toml`. Codex adds that text to every
  conversation, whichever client starts it, and adds it on resume where it is
  missing or has changed. The file is written before Codex starts, for a launch
  with remote control and for every resumed visit, because the person can open
  any earlier conversation there. A conversation that began with the approved
  text then holds it twice. A new visit without remote control can have no such
  conversation, and its launch removes the file.
  An organisation's requirements for a ChatGPT workspace rank above this file in
  Codex, so if they set the same field, theirs apply and Sproozi's text is the
  one that is left out. The agent can change the file, as it can its
  conversation: this keeps an administrator's guidance in place and is no
  security boundary.
- **The link stays out of commits.** Claude Code tells its model to add the
  remote session's link to commit messages and pull requests. Its setting
  `attribution.sessionUrl` turns that off, and each managed launch sets it.
- **Links and codes are checked.** The sandbox reports them, so each registry entry
  has their exact form. The placement and the command
  refuse any other. A failure is one of a fixed list of reasons, which the
  command words itself. No text from the sandbox is printed.
- **The vendor's list shows a recognisable name**: the repository and the
  first eight characters of the session's ID. It is fixed at launch, and a
  session launched without one can't be switched on. Only a harness with remote
  control gets one. Codex gives its vendor the host name, so the Docker network
  anchor or the Pod of a Codex session launched for remote control has that
  name as its host name.

A harness adds remote control with three things: a `Remote` fact in the
harness registry, a route list for its provider, and a `remoteAdapter` in the
supervisor. The fact says whether the person gets a link or a pairing code,
and whether the harness must be launched for it. Guard tests require all three
together.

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
- **A setting for each request.** Finer control, but each new route would need a
  decision from every person. A permission covers a group with one meaning.
- **One switch, on or off, for everything in the account.** Simpler, but what
  only reads and what sends or changes something would then be allowed or denied
  together.
- **Keep it on across resume and move.** One command less. But it would open a
  session again without the person asking, and a destination cluster might not
  offer it.
- **Open the harness's sign-in link on the person's machine.** The sandbox
  chooses that address, so each vendor's forms would have to be checked. The
  terminal already shows the link. Left out.

- **Run every Codex session as two processes.** Then any of them could be
  switched on. But it changes how every Codex session starts, signs in and
  stops, for a feature that most don't use.
- **Codex's own `codex remote-control` daemon.** It manages itself in the
  background and can outlive the terminal. The supervisor couldn't settle a
  stop, and the terminal would not share the phone's conversation.
- **Only stop checking a conversation's instructions.** Smaller. But a
  conversation started in the app would then go on without the approved ones in
  every later visit, and a changed `config.json` would go unnoticed.
- **Write the file only where the conversation lacks the text.** It avoids the
  repeated text. But the launch knows only the conversation that it opens, and
  Codex tells the model that the text no longer applies to one that had it from
  an earlier launch's file.
- **Have the app server or the supervisor add the text to each conversation.**
  `thread/inject_items` can. But the supervisor would have to notice each new
  conversation before its first turn, and do it again after each resume.
- **Give the app's conversations no end of their own**, by refusing to save them.
  But they are the person's work, and the app makes starting one look harmless.
- **Read the frames of Codex's WebSocket.** The gateway could then refuse
  single requests from a phone. But the protocol is private and changes with
  the client. A wrong guess would break the session or pass what it should
  refuse.

## Tradeoffs and consequences

- While it is on, the conversation goes to the vendor's remote-control service
  as well as its model API. Anyone who is signed in to the same account can
  prompt the agent, within the session's policy.
- The gateway doesn't check whose account that is. An agent that was misled into
  using someone else's sign-in can let that person prompt it and read what it
  sends. The guard for sign-in values finds plain copies only, and nothing that
  an agent sends over Codex's WebSocket can be checked. The first value a
  session presents proves nothing, because the agent chooses it. So the command
  warns each time it switches remote control on, as soon as the gateway may serve
  it, also while the agent still connects or isn't signed in.
- The guard doesn't know refresh tokens, or access tokens that the session hasn't
  used yet. An agent that reads its own sign-in file can send the refresh token
  out in plain text, for example into a remote session of another account. It
  stays usable until it is revoked. Learning refresh tokens from the sign-in
  requests belongs with the account check under "Revisit conditions".
- The agent's code can read the profile and roles of the account it is signed
  in to, which hold the email address and the organisation's name. It could
  already use that account's sign-in for model calls.
- A paired phone can do more with Codex than send prompts. Codex's app server
  also runs commands and reads and writes files for it. The sandbox's limits
  still apply.
- An agent that uses a person's own sign-in can already use that account. Codex's
  remote control gives it one more way to send the sign-in token out: to a phone
  paired with its device.
- A task whose workspace policy makes Codex ask has nobody to answer, and waits
  until its deadline.
- The agent can reach Codex's app server, because it runs as the same user. It
  could switch remote control on there, which the gateway refuses while the
  switch is off. While it is on, the agent could make a pairing code itself.
- While it is on, the agent can enrol more devices under the session's name
  and make pairing codes for them. It could also stand in for another device of
  the account if it knew that device's server ID and installation ID, and so
  receive that device's prompts. It can't send prompts to another device.
  The gateway doesn't tie a server ID to the session: the ID outlives a visit,
  so the check would need a record that moves with the session.
- Any session of a login can read and change the login's list of installation
  IDs. One that enrols with another session's ID becomes that device to the
  vendor, and can receive its prompts. The lock that gives an ID to one session
  is in the store that the sandbox holds, so the gateway can't see it. An
  alternative is deferred: the trusted side keeps the login's IDs outside the
  sandbox and assigns one to each visit, and the gateway refuses to enrol under
  another. That would keep the sessions apart, and a paired phone paired. It
  needs a list for each login on the trusted side, the ID in the launch and in
  the visit's grant, and a way to keep it when a session moves. Tying an ID to
  the first session that used it isn't enough: a hostile one could be first and
  shut the other out, and a restart would forget it.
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
  can't list the files. With `account` denied, Claude Code gives the model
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
- Codex's remote control and app server are experimental, and a new version can
  change them. `TestStockCodexIsControlledFromAPhone` runs the pinned client
  against a fake service.
- A person who attaches while the supervisor types waits for up to a few
  seconds for their keys.
- The local service asks an executor what it is, as it already did to connect,
  to know whether it takes the name for remote control. An agent image can't be
  asked, so the launch is sent again without the name when the image refuses it.
  A cluster's controller can't do that: the agent image there must be updated
  before an administrator offers remote control.
- The agent can switch Codex's remote control on while the gateway refuses it.
  After each refusal Codex waits longer before it tries again, up to 30 seconds,
  and a person's request would wait with it. So the supervisor switches it off in
  Codex once for each request, which ends that wait. Doing so on every error
  would repeat a request that OpenAI refused without the wait it expects.

## Revisit conditions

- A vendor offers a supported interface for switching remote control on, which
  would replace the typing.
- A pinned client makes other requests for it, or needs none at its start.
- People ask for it to stay on across a resume.
- Codex stops reading `/etc/codex/requirements.toml`, gives
  `additional_developer_instructions` another meaning, or lets a client's own
  instructions add to the app server's instead of replacing them.
- A vendor accepts a credential that the gateway can hold.
- A session should serve only its person's account. They would confirm the
  account at the command line, from what the vendor says about the stored
  sign-in, and the gateway would keep that outside the sandbox. It would then
  refuse remote control under any other account. That needs a decision record of
  its own, with how a changed sign-in is confirmed again.
- Codex sessions of one login should not be able to stand in for each other, for
  example because people run work they don't trust beside other work under the
  same login, or because the login's IDs get a place outside the sandbox for
  another reason. The trusted side then assigns each visit its installation ID.
- A vendor offers a credential limited to one remote session. The sandbox would
  then no longer reach the account's others.

## Links

- [Remote control guide](../guides/remote-control.md),
  [session commands](../reference/session-commands.md#remote-control),
  [cluster executors](../reference/cluster-executors.md#remote-control) and
  [security hardening](../reference/security-hardening.md#remote-control-lets-others-prompt-the-agent)
- `internal/harness/remote_control.go`,
  `internal/endpoints/model/remote_control.go`,
  `internal/endpoints/model/remote_relay.go`,
  `internal/endpoints/model/codex_remote.go`,
  `cmd/native-session/remote.go`, `cmd/native-session/codex_remote.go`,
  `cmd/native-session/codex_installation.go`, `cmd/sproozi/remote_control.go`
- Builds on [ADR 0047](0047-harnesses-sign-in-to-their-own-model-providers.md),
  [ADR 0035](0035-bounded-graceful-stops-and-settled-input.md) and
  [ADR 0097](0097-cluster-says-where-remote-says-who-controls.md)
