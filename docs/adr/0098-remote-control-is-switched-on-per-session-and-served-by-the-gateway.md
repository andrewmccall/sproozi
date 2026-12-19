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
- **The gateway serves only recorded requests.** Each provider lists the exact
  methods and paths that the pinned client makes. The gateway forwards the
  harness's own sign-in, or the token that the vendor issued for the remote
  session, and never a credential that the gateway holds. It logs the method,
  path and status. These requests use no model budget.
- **Codex's requests are passed on field by field.** They act on the whole
  ChatGPT account, not on one session as Claude Code's paths do. The gateway
  serves three beside the WebSocket: enrol a device, renew it, and make a
  pairing code. It refuses a body with an unknown field, a missing one or a
  value out of form, writes the body again itself, and sends only the headers
  that the pinned client sends. It passes on at most eight accepted enrolments a
  visit, counted in each gateway process: an honest client needs one, and a
  shared count would need a store for little more safety. The device's name must
  be the session's own, so it can't pass for another machine. The requests with which an app lists,
  controls or removes devices are not served.
- **Codex gets one WebSocket.** Codex exchanges everything with a paired phone
  over one WebSocket to `chatgpt.com`. The gateway serves an upgrade only to
  that exact host and path, and only while the switch is on. It checks the
  switch before it dials, dials a fixed address over verified TLS, and answers
  the harness only after the vendor has accepted. One connection lasts at most
  as long as a model call and carries at most 256 MiB each way. Codex then
  connects again. Every other upgrade is still refused, including the one
  Codex tries for its model. The gateway can't read what the WebSocket
  carries: it logs the method, path and status.
- **Two reads are served before the switch.** Claude Code reads its account's
  profile and roles when it starts, and has no remote-control command without
  them. The gateway serves these reads to every session that could be switched
  on. Otherwise switching on would need a restart.
- **The supervisor operates Claude Code's own command.** It types the command
  into the harness's terminal, as a person would. It waits until nobody has
  typed for two seconds, holds attached keys back while it types, puts a draft
  aside and waits until it is back, and types nothing while a dialog is open.
  It looks for a dialog again, and for the command in the harness's own menu,
  immediately before it presses Enter. When the harness isn't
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
- **A stop switches it off first.** The switch goes off before the stop waits
  for the turn, so no new prompt can arrive. A prompt from the phone that
  already runs is an ordinary turn, and the stop waits for it. If that stop
  times out, remote control stays off.
- **A resumed or moved session starts with it off.** The new visit is a new
  grant, perhaps on a machine whose administrator doesn't offer it. `resume
  --remote` or `sproozi remote ID` switches it on again.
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
- **Read the frames of Codex's WebSocket.** The gateway could then refuse
  single requests from a phone. But the protocol is private and changes with
  the client. A wrong guess would break the session or pass what it should
  refuse.

## Tradeoffs and consequences

- While it is on, the conversation goes to the vendor's remote-control service
  as well as its model API. Anyone who is signed in to the same account can
  prompt the agent, within the session's policy.
- The agent's code can read the profile and roles of the account it is signed
  in to, which hold the email address and the organisation's name. It could
  already use that account's sign-in for model calls.
- A paired phone can do more with Codex than send prompts. Codex's app server
  also runs commands and reads and writes files for it. The sandbox's limits
  still apply.
- An agent that uses a person's own sign-in can already use that account. Codex's
  remote control gives it one more way to send the sign-in token out: to a phone
  paired with its device.
- The agent can reach Codex's app server, because it runs as the same user. It
  could switch remote control on there, which the gateway refuses while the
  switch is off. While it is on, the agent could make a pairing code itself.
- While it is on, the agent can enrol more devices under the session's name
  and make pairing codes for them. It could also stand in for another device of
  the account if it knew that device's server ID and installation ID, and so
  receive that device's prompts. It can't send prompts to another device.
  The gateway doesn't tie a server ID to the session: the ID outlives a visit,
  so the check would need a record that moves with the session.
- Any session of a login can change the login's list of installation IDs. The
  worst result is a new device in the vendor's list.
- A sandbox can make the recorded requests itself while the switch is on, and
  so talk to the remote-control service in its own words. The sign-in already
  gives it a channel to the same vendor through the model API.
- The supervisor depends on words in the harness's terminal, such as Claude
  Code's menu. A new client version can change them. Then switching on fails
  with a reason and the session keeps running. `TestStockClaudeRemoteControl`
  runs the pinned client against a fake service and fails first.
- Codex's remote control and app server are experimental, and a new version can
  change them. `TestStockCodexIsControlledFromAPhone` runs the pinned client
  against a fake service.
- Claude Code adds the session's link to commit messages and pull request
  texts that it writes while remote control is on.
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
