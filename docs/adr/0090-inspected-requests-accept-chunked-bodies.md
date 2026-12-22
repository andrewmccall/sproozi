# 0090: Inspected requests accept chunked bodies

Status: accepted
Date: 2026-12-05

## Problem and constraints

The inspected transport refused every request with a transfer coding, with a
plain-text 403 that it did not record. Git sends `git-receive-pack` chunked
when the pack is larger than `http.postBuffer`, 1 MiB by default, so a push of
that size failed with no explanation. No record or test said why the refusal
existed; it came with the first commit. Its likely purpose was to stop request
smuggling: a body whose length the gateway and an upstream read differently.

The transport parses each inspected request with Go's HTTP/1.1 server, on a
connection that belongs to one execution. Go's server passes through only a
single `chunked` coding, removes a `Content-Length` sent with it, and answers
any other coding with 501 before a handler runs.

## Decision

- **A chunked body is accepted on every route.** The handler reads the body
  Go's server decoded. `serveInspected` clears the request's
  `TransferEncoding` and `Trailer` before dispatch, so no handler, including
  one that clones the request, can pass on the client's framing.
- **Declared trailers are refused.** A request with a `Trailer` header is
  refused, not served without its trailers: no client the gateway serves sends
  them, handlers forward headers only, and dropping trailer fields silently
  would surprise the client.
- **Connection headers stop at the gateway.** `serveInspected` removes the
  hop-by-hop headers (`Connection`, `Proxy-Connection`, `Keep-Alive`,
  `Proxy-Authenticate`, `Proxy-Authorization`, `Te`, `Trailer`,
  `Transfer-Encoding`, `Upgrade`) and every header the client's `Connection`
  header names, in one place for every handler.
- **Reads send no body.** The Kubernetes read, git discovery (`info/refs`) and
  account reads through the sign-in relay send no body upstream, whatever the
  workload sent.
- **Every transport refusal is recorded.** A request the transport does not
  serve (another host, an absolute target, CONNECT inside the connection, a
  protocol upgrade or declared trailers) is refused with 403 and an audit
  record whose reason names what was unsupported.

## Why a body cannot be smuggled

No route forwards the client's bytes. Each handler builds its upstream request
as a Go `http.Request` and sends it through Go's or client-go's transport,
which writes its own framing: a known length for a body the handler buffered
or rebuilt, chunked for a streamed body. The upstream sees one framing, the
gateway's. The tests send each handler family a chunked request and record what
a TLS upstream received:

| Route | Upstream framing |
| --- | --- |
| git push (`git-receive-pack`) | Chunked, the bytes unchanged |
| GitHub GraphQL | `Content-Length` of the rebuilt body |
| GitHub pull request create (REST) | Chunked, the rebuilt body |
| Anthropic Messages | `Content-Length` |
| Copilot | `Content-Length` |
| ChatGPT backend | `Content-Length` |

None carried a trailer. The REST pull request create sends its rebuilt,
bounded body chunked because `doUpstream` gives Go a body whose length it
cannot see; it did so before this decision too.

## Bounds

No handler used `Content-Length` as a bound, so every bound applies to a
chunked body unchanged:

| Route | Request body |
| --- | --- |
| Model routes | 1 MiB, before and after decoding; 16 MiB under the harness's own sign-in |
| Sign-in and account relay | 64 KiB; a GET sends none |
| Named MCP and the control connection | 64 KiB |
| GitHub pull request create and GraphQL | 1 MiB |
| git push | 64 KiB of commands; the pack is streamed |
| git fetch (`git-upload-pack`) | Streamed |
| Egress destination | Streamed |
| Kubernetes read, git discovery, packages | None sent |

A streamed body is bounded by time, the request deadline, not by bytes. It
passes through without being held in memory.

The model limit was 1 MiB for every credential. Changed 2026-12-19: photos
travel inside a model request, in every later one of the conversation too, so a
person's own sign-in gets 16 MiB, as a phone's photo needs. Such a body isn't
streamed, because the gateway checks its JSON. So all bodies over 1 MiB together
hold at most 256 MiB in a gateway process, and one execution's 64 MiB. One over
that waits up to ten seconds and then gets a 503 to try again; one over the
limit gets a 413 with a sentence for the person. A credential that the gateway
holds keeps 1 MiB: an administrator pays for it, and more workloads share it.

## Alternatives

- **Accept chunked only for git smart HTTP.** It would put route knowledge in
  the transport while every handler already bounds what it reads.
- **Keep the refusal, record it and document it.** Pushes over 1 MiB would
  still fail.
- **Drop declared trailers.** The client would not learn that fields it sent
  were not delivered.

## Tradeoffs and consequences

- A client that streams an upload to an egress destination now reaches it.
  The upload is bounded by the request deadline, as one with a
  `Content-Length` was.
- A client that sends trailers is refused.
- A header the client nominates in `Connection` never reaches a handler, so a
  client that names a header it also needs upstream loses it.

## Revisit when

A client the gateway serves needs trailers, a handler begins to forward the
client's bytes rather than a Go request, or the transport serves HTTP/2 to the
workload.

## Links

- [Inspected transport](../../internal/proxytransport/gateway.go)
- [Framing tests](../../cmd/gateway/framing_test.go),
  [transport tests](../../internal/proxytransport/framing_test.go)
- [Gateway request bodies](../reference/required-secrets-and-config.md#gateway-request-bodies)
