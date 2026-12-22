package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// maxRemoteBytes bounds one remote-control upload; a harness sends the
// conversation in batches.
const maxRemoteBytes = 8 << 20

// maxAccountFileBytes bounds one file that a harness downloads from the
// person's account. Photos and ordinary documents are smaller.
const maxAccountFileBytes = 32 << 20

// remoteRecheck is how often an open event stream is checked against the
// visit's switch. A stop waits longer than this after switching remote
// control off before it takes a turn as the last (cmd/native-session
// inputSettle and turnlessSettle), so no later prompt arrives.
const remoteRecheck = time.Second

// RemoteRoute is one request a harness's remote control makes: an exact path
// and its methods.
type RemoteRoute struct {
	Path    *regexp.Regexp
	Methods []string
	// Stream marks a request whose answer stays open to carry prompts.
	Stream bool
	// Query holds the parameters the request may have; without it, it may
	// have no query string at all.
	Query map[string]*regexp.Regexp
	// Start marks an account read the harness makes as it starts, to learn
	// whether the account has remote control. It is served to every visit
	// that can have it switched on, before anyone does.
	Start bool
	// Limit, if set, bounds the answer in bytes.
	Limit int64
	// Ordinary marks a request that the harness also makes in a session
	// without remote control. It needs no switch.
	Ordinary bool
	// Account marks a request that reads what the person keeps in their
	// account, which needs the account permission too. One that sends or
	// changes something never depends on it.
	Account bool
	// Body checks the body and returns what is sent; without it, none is.
	Body remoteShape
	// Headers, if set, are the only headers sent, each in its form. Without it
	// accountHeaders are, as the harness wrote them.
	Headers remoteHeaders
	// Archives marks the requests for which the harness names the organisation.
	Archives bool
	// Own, if set, reports whether a request with these headers and this body is
	// for the device of the session with this remote name.
	Own func(remoteName string, header http.Header, body []byte) bool
	// MaxBody bounds the body; zero selects maxRemoteBytes.
	MaxBody int64
	// PerVisit, if set, is how many of these requests a vendor may accept
	// from one visit. Each gateway process counts its own.
	PerVisit int
}

// RemoteAccess is what the gateway serves an execution of its harness's
// remote control: nothing, the reads at its start, or all of it.
type RemoteAccess int

const (
	// RemoteNone: the visit can't have remote control switched on.
	RemoteNone RemoteAccess = iota
	// RemoteOffered: it can, and nobody has.
	RemoteOffered
	// RemoteOn: a person switched it on.
	RemoteOn
)

// claudeRemoteSession is a remote session's ID on these paths. The archive
// paths name the same session with another prefix.
const claudeRemoteSession = `/v1/code/sessions/(cse_[A-Za-z0-9]{1,64})`

// claudeRemoteRoutes are the requests stock Claude Code 2.1.348 was recorded
// making on api.anthropic.com for remote control, with the two account reads
// it makes first.
var claudeRemoteRoutes = []RemoteRoute{
	{Path: regexp.MustCompile(`^/api/oauth/(?:profile|claude_cli/roles)$`), Methods: []string{http.MethodGet}, Start: true},
	{Path: regexp.MustCompile(`^/v1/code/sessions$`), Methods: []string{http.MethodPost}, Body: claudeRemoteCreate},
	// Read before reconnecting to an earlier remote session.
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `$`), Methods: []string{http.MethodGet}},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/bridge$`), Methods: []string{http.MethodPost}, Body: remoteNothing},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/client/presence$`), Methods: []string{http.MethodPost},
		Body: remoteReport},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker$`), Methods: []string{http.MethodGet}},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker$`), Methods: []string{http.MethodPut},
		Body: remoteReport},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker/events/stream$`), Methods: []string{http.MethodGet},
		Stream: true, Query: claudeRemoteStream},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker/events$`), Methods: []string{http.MethodPost},
		Body: remoteReport},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker/events/delivery$`), Methods: []string{http.MethodPost},
		Body: remoteReport},
	{Path: regexp.MustCompile(`^` + claudeRemoteSession + `/worker/heartbeat$`), Methods: []string{http.MethodPost},
		Body: remoteReport},
	// Switching off archives the remote session. A resumed conversation
	// unarchives its own to continue it; refused, the client starts another
	// without the earlier messages.
	{Path: regexp.MustCompile(`^/v1/sessions/session_[A-Za-z0-9]{1,64}/(?:archive|unarchive)$`),
		Methods: []string{http.MethodPost}, Body: remoteNothing, Archives: true},
	// An attachment that the app stored apart from its prompt. The client asks
	// for one only under remote control. The gateway can't tell whether a
	// prompt named the file, so an agent can read any whose ID it knows.
	{Path: regexp.MustCompile(`^/api/oauth/files/(?:[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}|file_[A-Za-z0-9]{1,64})/content$`),
		Methods: []string{http.MethodGet}, Query: claudeAccountFile, Account: true, Limit: maxAccountFileBytes},
	// The plan's limits, for /usage in any session.
	{Path: regexp.MustCompile(`^/api/oauth/usage$`), Methods: []string{http.MethodGet}, Query: claudeAccountUsage,
		Account: true, Ordinary: true, Limit: maxRemoteBytes},
}

// claudeAccountUsage are the parameters that the client's strings add to the
// usage request. It was recorded without any.
var claudeAccountUsage = map[string]*regexp.Regexp{
	"skip_spend":    regexp.MustCompile(`^1$`),
	"cedar_ember":   regexp.MustCompile(`^1$`),
	"at_wall":       regexp.MustCompile(`^1$`),
	"kind_fountain": regexp.MustCompile(`^1$`),
}

// claudeAccountFile are the copies of a file that the client can ask for.
var claudeAccountFile = map[string]*regexp.Regexp{
	"model_copy":    regexp.MustCompile(`^inference_highres$`),
	"for_container": regexp.MustCompile(`^true$`),
}

// RemoteControl serves a vendor's remote-control requests beside its model
// API, only to a visit a person switched remote control on for, and forwards
// only the credential the harness sends: its own sign-in, or the token the
// vendor issued it for the remote session. A request whose body or query
// isn't of the recorded shape is refused. Every other request, and every
// other visit's, reaches Next, which refuses what it does not serve. It
// charges no budget and records a request's method, path and status, never its
// query, headers or body (ADR 0098).
type RemoteControl struct {
	Next    http.Handler
	Access  func(context.Context, *gateway.ExecutionGrant) RemoteAccess
	Account func(context.Context, *gateway.ExecutionGrant) bool
	Routes  []RemoteRoute
	// RelayPath is the one path where the vendor's WebSocket is served, if
	// the harness opens one (remote_relay.go).
	RelayPath   string
	UpstreamURL string
	HTTPClient  *http.Client
	AuditLogger audit.Writer
	// accepted counts the PerVisit requests by execution UID.
	mu       sync.Mutex
	accepted map[string]int
	// bodies replaces largeBodies in a test.
	bodies *bodyPool
}

// count adds n to the visit's accepted requests and reports whether they stay
// within limit. It adds nothing if not.
func (h *RemoteControl) count(visit string, n, limit int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.accepted[visit]+n > limit {
		return false
	}
	if h.accepted == nil {
		h.accepted = map[string]int{}
	}
	h.accepted[visit] += n
	return true
}

// access is what the visit that holds grant is served: nothing of remote
// control where a gateway doesn't offer it.
func (h *RemoteControl) access(ctx context.Context, grant *gateway.ExecutionGrant) RemoteAccess {
	if h.Access == nil {
		return RemoteNone
	}
	return h.Access(ctx, grant)
}

// serves reports whether the visit that holds grant may make route's request
// now.
func (h *RemoteControl) serves(ctx context.Context, grant *gateway.ExecutionGrant, route RemoteRoute) bool {
	needs := RemoteOn
	switch {
	case route.Ordinary:
		needs = RemoteNone
	case route.Start:
		needs = RemoteOffered
	}
	return h.access(ctx, grant) >= needs && (!route.Account || h.Account != nil && h.Account(ctx, grant))
}

// route is the route that serves r, if any.
func (h *RemoteControl) route(r *http.Request) (RemoteRoute, bool) {
	// An unusually encoded path could read differently upstream.
	if r.URL.RawPath != "" {
		return RemoteRoute{}, false
	}
	i := slices.IndexFunc(h.Routes, func(route RemoteRoute) bool {
		return route.Path.MatchString(r.URL.Path) && slices.Contains(route.Methods, r.Method) &&
			(route.Query != nil || r.URL.RawQuery == "" && !r.URL.ForceQuery)
	})
	if i < 0 {
		return RemoteRoute{}, false
	}
	return h.Routes[i], true
}

func (h *RemoteControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if proxytransport.Upgrading(r.Context()) {
		h.serveRelay(w, r)
		return
	}
	route, ok := h.route(r)
	grant, identified := gateway.IdentityFromContext(r.Context())
	if !ok || !identified || !h.serves(r.Context(), grant, route) {
		h.Next.ServeHTTP(w, r)
		return
	}
	e := gateway.AuditEvent(r.Context(), r.Method+" "+r.URL.Path)
	e.Service = "remote-control"
	if route.Account {
		e.Service = "account"
	}
	// The request ends soon after the visit may no longer make it, whatever it
	// waits for.
	ctx, end := h.whileServed(r.Context(), grant, route)
	defer end()
	header, query, body, err := h.checked(r.WithContext(ctx), route, grant.RemoteName)
	if err != nil {
		h.refuseBody(w, r, e, grant, route, err)
		return
	}
	defer body.release()
	target := r.URL.Path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	if carriesCredential(ctx, header, target, body.data) {
		h.refuse(w, r, e, http.StatusForbidden, gateway.ErrCredentialLeak.Error())
		return
	}
	// The harness may have held the body back until now.
	if !h.serves(ctx, grant, route) {
		h.refuseEnded(w, r, e, grant, route)
		return
	}
	if route.Stream {
		// The stream may last as long as a model call. Claude Code then opens
		// it again, which doesn't count towards the drops it gives up after.
		extended, end := proxytransport.ExtendModelCall(r.Context(), modelCallLimit(grant))
		defer end()
		var cut context.CancelFunc
		ctx, cut = h.whileServed(extended, grant, route)
		defer cut()
	}
	// Once the vendor may have read the request, it counts even if no answer
	// arrives: hanging up must not give it back.
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	upstream, err := http.NewRequestWithContext(ctx, r.Method, h.UpstreamURL+target, bytes.NewReader(body.data))
	if err != nil {
		h.refuse(w, r, e, http.StatusInternalServerError, "failed to build the remote control request")
		return
	}
	upstream.Header = header
	if route.PerVisit != 0 && !h.count(grant.Execution.UID, 1, route.PerVisit) {
		h.refuse(w, r, e, http.StatusTooManyRequests, "too many of these remote control requests in this session")
		return
	}
	client := *h.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(upstream)
	if route.PerVisit != 0 && (err != nil && !sent.Load() || err == nil && resp.StatusCode >= http.StatusMultipleChoices) {
		h.count(grant.Execution.UID, -1, route.PerVisit)
	}
	if err != nil {
		if r.Context().Err() != nil || !h.serves(r.Context(), grant, route) {
			h.refuseEnded(w, r, e, grant, route)
			return
		}
		h.refuse(w, r, e, http.StatusBadGateway, "the remote control request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if route.Limit > 0 && resp.ContentLength > route.Limit {
		h.refuse(w, r, e, http.StatusRequestEntityTooLarge, "the file is larger than the gateway passes on")
		return
	}
	// Recorded when the answer starts: the event stream lasts as long as its
	// connection.
	e.Allowed, e.Outcome, e.UpstreamStatus = true, audit.Served, resp.StatusCode
	if h.AuditLogger != nil {
		gateway.Record(r.Context(), h.AuditLogger, e)
	}
	if contentType := resp.Header.Get(contentTypeHeader); contentType != "" {
		w.Header().Set(contentTypeHeader, contentType)
	}
	if after := resp.Header.Get("Retry-After"); after != "" {
		w.Header().Set("Retry-After", after)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	route.answer(w, resp.Body)
}

// answer streams an answer's body to the harness.
func (route RemoteRoute) answer(w http.ResponseWriter, body io.Reader) {
	control := http.NewResponseController(w)
	// The harness waits for the stream's status before its first event.
	_ = control.Flush()
	answer := body
	if route.Limit > 0 {
		answer = io.LimitReader(body, route.Limit)
	}
	_, err := io.Copy(flushingWriter{w, control}, answer)
	if route.Limit == 0 {
		return
	}
	if more, _ := io.ReadFull(body, make([]byte, 1)); err != nil || more != 0 {
		// Cut the connection: part of a file must not look like all of it.
		panic(http.ErrAbortHandler)
	}
}

// remoteUnknown is for the gateway's log and a harness that shows it. Claude
// Code shows only the status, which the supervisor reads for the person.
const remoteUnknown = "Sproozi did not send this request, because it is not one that the agent is known to make. " +
	"If the agent was updated, update Sproozi too."

// remoteOver answers a request that was begun while the visit could make it.
const remoteOver = "this request is no longer allowed: remote control was switched off, the session stopped or a permission changed"

// Why a request ended before the vendor answered, if the visit could still make it.
const (
	remoteLeft  = "the agent gave up on this request or its connection ended before the vendor answered"
	remoteLate  = "the request reached the gateway's time limit before the vendor answered"
	remoteEnded = "the request ended before the vendor answered; the gateway doesn't know which side ended it"
)

// refuseEnded refuses a request that was begun while the visit could make it
// and can't go on, and records what ended it.
func (h *RemoteControl) refuseEnded(w http.ResponseWriter, r *http.Request, e audit.Event,
	grant *gateway.ExecutionGrant, route RemoteRoute,
) {
	// A request that has ended can't read the switch, so read it without.
	ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
	defer stop()
	serves, cause := h.serves(ctx, grant, route), context.Cause(r.Context())
	switch {
	case cause == nil, errors.Is(cause, proxytransport.ErrRevoked), !serves && ctx.Err() == nil:
		h.refuse(w, r, e, http.StatusForbidden, remoteOver)
	case errors.Is(cause, context.DeadlineExceeded), errors.Is(cause, proxytransport.ErrLifetime):
		h.refuse(w, r, e, http.StatusBadGateway, remoteLate)
	case serves && cause == context.Canceled: //nolint:errorlint // the gateway's own causes wrap it.
		h.refuseAs(w, r, e, http.StatusBadGateway, audit.Cancelled, remoteLeft)
	default:
		h.refuse(w, r, e, http.StatusBadGateway, remoteEnded)
	}
}

// checked returns the header, the query and the body that r sends, rebuilt from
// what the route knows, for the session with this remote name. The caller
// releases the body.
func (h *RemoteControl) checked(r *http.Request, route RemoteRoute, remoteName string) (http.Header, url.Values, *modelBody, error) {
	query, err := remoteQuery(r.URL.RawQuery, route.Query)
	if err != nil {
		return nil, nil, nil, err
	}
	header, err := route.header(r, query)
	if err != nil || route.Body == nil {
		return header, query, &modelBody{}, err
	}
	if r.Header.Get("Content-Encoding") != "" {
		return nil, nil, nil, errRemoteShape
	}
	limit, pool := route.MaxBody, h.bodies
	if limit == 0 {
		limit = maxRemoteBytes
	}
	if pool == nil {
		pool = largeBodies
	}
	body, err := readModelBody(r, limit, pool)
	if err != nil {
		return nil, nil, nil, err
	}
	if int64(len(body.data)) > limit {
		err = errBodyTooLarge
	} else {
		err = route.shape(r, body, header, remoteName)
	}
	if err != nil {
		body.release()
		return nil, nil, nil, err
	}
	return header, query, body, nil
}

// shape replaces the body by what is sent of it.
func (route RemoteRoute) shape(r *http.Request, body *modelBody, header http.Header, remoteName string) error {
	done, err := body.check(r.Context())
	if err != nil {
		return err
	}
	defer done()
	session := ""
	if named := route.Path.FindStringSubmatch(r.URL.Path); len(named) > 1 {
		session = named[1]
	}
	if body.data, err = route.Body(session, body.data); err != nil || route.Own != nil && !route.Own(remoteName, header, body.data) {
		return errRemoteShape
	}
	return nil
}

// refuseBody refuses a request that could not be read or isn't known.
func (h *RemoteControl) refuseBody(w http.ResponseWriter, r *http.Request, e audit.Event,
	grant *gateway.ExecutionGrant, route RemoteRoute, err error,
) {
	switch {
	case errors.Is(err, gateway.ErrCredentialLeak):
		h.refuse(w, r, e, http.StatusForbidden, gateway.ErrCredentialLeak.Error())
	case errors.Is(err, errBodiesHeld):
		// The harness reads the answer only once it has sent the rest.
		_, _ = io.CopyN(io.Discard, r.Body, maxRemoteBytes)
		w.Header().Set("Retry-After", "5")
		h.refuse(w, r, e, http.StatusServiceUnavailable, "Sproozi is sending as many large requests as it can. Try again in a moment.")
	case r.Context().Err() != nil:
		h.refuseEnded(w, r, e, grant, route)
	default:
		h.refuse(w, r, e, harness.RemoteUnknownStatus, remoteUnknown)
	}
}

// carriesCredential reports whether a request has a sign-in value of its run
// anywhere but in its credential. The credential can be another account's, so
// the vendor being the right one isn't enough. It finds plain copies only.
func carriesCredential(ctx context.Context, header http.Header, target string, body []byte) bool {
	texts := []string{target}
	for name, values := range header {
		if name != credentialHeader {
			texts = append(texts, values...)
		}
	}
	return gateway.CarriesCredential(ctx, body, texts...)
}

// accountHeaders are what the pinned clients send with the requests whose
// route names no headers of its own. Any other is left out: it could change
// the request's method, whom it is for or which part of a file it reads.
var accountHeaders = []string{credentialHeader, contentTypeHeader, "Accept", userAgentHeader, "Cache-Control",
	"Anthropic-Version", "Anthropic-Beta", "Anthropic-Client-Platform", "Anthropic-Client-Version", "X-Ccr-Upload-Attempt",
	originatorHeader, "Chatgpt-Account-Id", "X-Openai-Fedramp", "X-Openai-Internal-Codex-Residency", codexInstallationHeader}

// header returns the headers that r sends.
func (route RemoteRoute) header(r *http.Request, query url.Values) (http.Header, error) {
	if route.Headers != nil {
		return route.Headers.keep(r.Header)
	}
	header := http.Header{}
	for _, name := range accountHeaders {
		if values := r.Header.Values(name); len(values) != 0 {
			header[name] = values
		}
	}
	if values := r.Header.Values(organizationHeader); route.Archives && len(values) != 0 {
		header[organizationHeader] = values
	}
	if cursor := query.Get(claudeRemoteCursor); cursor != "" {
		header.Set(remoteCursorHeader, cursor)
	}
	return header, nil
}

const organizationHeader = "X-Organization-Uuid"

// whileServed ends ctx soon after the visit that holds grant may no longer
// make route's request.
func (h *RemoteControl) whileServed(ctx context.Context, grant *gateway.ExecutionGrant, route RemoteRoute) (context.Context, context.CancelFunc) {
	served, end := context.WithCancel(ctx)
	go func() {
		defer end()
		ticker := time.NewTicker(remoteRecheck)
		defer ticker.Stop()
		for {
			select {
			case <-served.Done():
				return
			case <-ticker.C:
				if !h.serves(served, grant, route) {
					return
				}
			}
		}
	}()
	return served, end
}

func (h *RemoteControl) refuse(w http.ResponseWriter, r *http.Request, e audit.Event, status int, reason string) {
	h.refuseAs(w, r, e, status, gateway.RefusalOutcome(status), reason)
}

func (h *RemoteControl) refuseAs(w http.ResponseWriter, r *http.Request, e audit.Event, status int, outcome audit.Outcome, reason string) {
	e.DenyReason, e.Outcome = reason, outcome
	if h.AuditLogger != nil {
		gateway.Record(r.Context(), h.AuditLogger, e)
	}
	gateway.Refusal{Status: status, Type: "permission_error", Code: "remote_control_refused", Message: reason}.WriteJSON(w)
}

// flushingWriter sends each piece of an event stream as it arrives.
type flushingWriter struct {
	io.Writer
	control *http.ResponseController
}

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil {
		_ = w.control.Flush()
	}
	return n, err
}
