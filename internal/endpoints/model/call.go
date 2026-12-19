package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// Streaming defaults and bounds.
const (
	// DefaultOutputTokensPerSecond is R, the ceiling on output tokens per
	// second that prices the time an interrupted call ran.
	DefaultOutputTokensPerSecond = 250
	// DefaultIdleTimeout ends a provider response that sends nothing for
	// this long.
	DefaultIdleTimeout = 5 * time.Minute
	// maxEventBytes bounds the one event the parser holds. A Responses
	// response.completed event carries the whole output, so it is large.
	maxEventBytes = 8 << 20
	// inputBytesPerToken divides request bytes into estimated input tokens.
	inputBytesPerToken = 4
	readChunkBytes     = 32 << 10
)

// How a call was charged, recorded as the audit event's usageSource.
const (
	usageProvider    = "provider"
	usageEstimated   = "estimated"
	usageReservation = "reservation"
	// usageRecovered: the ledger had already settled the reservation's lease
	// at its recovery estimate, so this call's own charge was not recorded.
	usageRecovered = "recovered"
	// usageUnsettled: the ledger did not record the charge.
	usageUnsettled = "unsettled"
)

// How a call ended, recorded as the audit event's endReason.
const (
	endCompleted       = "completed"
	endClientCancelled = "client_cancelled"
	endDeadline        = "deadline"
	endUpstreamError   = "upstream_error"
	endBudgetCut       = "budget_cut"
	endParseLimit      = "parse_limit"
	endExceeded        = "exceeded"
	// endGatewayRestart ends a call its gateway stopped; the ledger records
	// the same reason when it recovers an abandoned reservation.
	endGatewayRestart = "gateway_restart"
)

// Reasons logged with "Charged model reservation in full".
const (
	reasonUnsizable   = "request references input the gateway cannot size"
	reasonProviderRun = "request enables a tool the provider runs itself"
	reasonParseLimit  = "provider event exceeded the parse limit"
	reasonBudgetCut   = "observed usage reached the reservation"
	reasonUnpriced    = "administrator pricing is unavailable"
	budgetCutMessage  = "model budget exhausted: the call reached its reservation"
	inputFromProvider = "provider"
	inputFromRequest  = "request_bytes"
	promptField       = "prompt"
	contentField      = "content"
	sseFormat         = "sse"
	typeField         = "type"
	fileField         = "file"
	messagesField     = "messages"
	outputField       = "output"
	maxTokensField    = "max_tokens"
	messageType       = "message"
	customToolType    = "custom"
	functionType      = "function"
	systemField       = "system"
	refusalType       = "refusal"
)

// reservationPlan is what one request reserves. A bounded plan holds the
// most the request can use; otherwise the call reserves all remaining
// capacity.
type reservationPlan struct {
	units, costMicros int64
	outputBound       int64
	bounded           bool
	// sizable is false when the request references input that its bytes do
	// not contain, so no estimate can bound an interrupted call.
	sizable bool
	// providerRun is true when the request enables a tool the provider runs
	// itself: its results become input the request bytes do not hold, so an
	// interrupted call is charged its whole reservation, as an unsizable one
	// is. Unlike an unsizable call it can still meet a budget cut, because
	// what the gateway observes is a lower bound on its usage.
	providerRun bool
}

// planReservation bounds a self-contained request whose content is all text
// (see operation) and that carries its operation's output bound. Each byte
// of text is at most one input token, so the reservation is the request bytes,
// the provider's tool prompt when it carries tools, and the output bound. It
// refuses an output bound that cannot be added to them, which no reservation
// or estimate of the call could hold.
func (h *Handler) planReservation(body []byte, path string, limits sprooziv1alpha1.EndpointBudget) (reservationPlan, error) {
	op := operations[path]
	textSized, tools := isObject(body), false
	if textSized {
		textSized, tools = op.textSized(body)
	}
	input := int64(len(body))
	if tools {
		input += op.toolPrompt
	}
	outputBound, field := requestTokenEstimate(body, op.outputBounds)
	if outputBound > math.MaxInt64-input {
		return reservationPlan{}, fmt.Errorf("request body field %s is too large", field)
	}
	unbounded := reservationPlan{outputBound: outputBound, sizable: !unsizableReference(body),
		providerRun: providerTools(body)}
	if !unbounded.sizable || unbounded.providerRun || !textSized || outputBound <= 0 {
		return unbounded, nil
	}
	plan := reservationPlan{units: input + outputBound, outputBound: outputBound, bounded: true, sizable: true}
	if limits.MaxCostMicros > 0 {
		modelPrice := h.price(requestModel(body))
		cost, err := modelPrice.Cost(price.Tokens{Category: highestInputRate(modelPrice), Count: input},
			price.Tokens{Category: price.Output, Count: outputBound})
		if err != nil || cost <= 0 {
			return unbounded, nil
		}
		plan.costMicros = cost
	}
	return plan, nil
}

// highestInputRate is the input-side category the price rates highest of
// input and the cache-write rates it states: a bounded reservation prices
// the request's bytes at it. A cache-write rate the price does not state
// cannot be the highest; a cache write in that category is unpriced, which
// settlement charges the whole reservation.
func highestInputRate(p price.Price) price.Category {
	highest := price.Input
	for _, c := range []price.Category{price.CacheWrite5m, price.CacheWrite1h} {
		rate, ok := p.Rate(c)
		if current, _ := p.Rate(highest); ok && rate > current {
			highest = c
		}
	}
	return highest
}

// price is the model's price, which states no rate when the table has no
// row for the model.
func (h *Handler) price(model string) price.Price {
	if h.Config.Pricing == nil {
		return price.Price{}
	}
	return h.Config.Pricing.Models[model]
}

// unsizableReference reports whether a request names input that its bytes do
// not contain: a stored response, conversation, message thread or prompt, an
// uploaded file, or a remote document or image. Only message content is inspected, so tool
// inputs and schemas that mention URLs are not references.
func unsizableReference(body []byte) bool {
	if !isObject(body) {
		return true // a body it cannot read is never assumed self-contained
	}
	for _, key := range []string{"previous_response_id", "conversation", promptField} {
		// Legacy completion prompts are text; only a prompt object is a reference.
		if raw, _ := member(body, key); !absent(raw) && (key != promptField || raw[0] == '{') {
			return true
		}
	}
	if thread, _ := member(body, "thread"); threadReference(thread) {
		return true
	}
	for _, key := range []string{messagesField, "input", systemField} {
		if content, _ := member(body, key); referencesContent(&cursor{data: content}) {
			return true
		}
	}
	return false
}

// threadReference reports whether an Anthropic message thread names a
// conversation the provider holds. Continuing a thread sends only the new
// messages, and the provider bills the stored ones too
// (platform.claude.com/docs/en/build-with-claude/message-threads). Creating
// one sends the whole conversation, so exactly that form is no reference; any
// other may be.
func threadReference(raw json.RawMessage) bool {
	if absent(raw) {
		return false
	}
	c := cursor{data: raw}
	if !c.enter('{') {
		return true
	}
	members, creates := 0, false
	for c.next() {
		members++
		named := string(c.key()) == typeField
		kind, _ := text(c.skip())
		creates = named && kind == "create"
	}
	return members != 1 || !creates
}

// referencesContent reads the next value, which holds content, and reports
// whether any of it points outside the request. It stops at the first that
// does.
func referencesContent(c *cursor) bool {
	if c.enter('[') {
		for c.next() {
			if referencesContent(c) {
				return true
			}
		}
		return false
	}
	if !c.enter('{') {
		c.skip()
		return false
	}
	var block contentBlock
	for c.next() {
		switch string(c.key()) {
		case typeField:
			block.kind, _ = text(c.skip())
			continue
		case "id":
			c.skip()
			block.named = true
			continue
		case "status":
			c.skip()
			continue
		case contentField, outputField:
			if referencesContent(c) {
				return true
			}
		case "source":
			block.source = c.skip()
		case fileField:
			block.file = c.skip()
		case "file_id":
			block.fileID = c.skip()
		case "file_url":
			block.fileURL = c.skip()
		case "image_url":
			block.imageURL = c.skip()
		case "encrypted_content":
			block.encrypted = c.skip()
		default:
			c.skip()
		}
		block.carries = true
	}
	return block.reference()
}

// contentBlock is what decides whether one content block or input item points
// outside the request.
type contentBlock struct {
	kind                                               string
	source, file, fileID, fileURL, imageURL, encrypted json.RawMessage
	// named is true when it has an id, and carries when it has any field
	// but its id, type and status.
	named, carries bool
}

// reference recognises the content blocks of Anthropic Messages, OpenAI
// Responses and chat completions that point outside the request.
func (b *contentBlock) reference() bool {
	present := func(raw json.RawMessage) bool { return !absent(raw) && string(raw) != `""` }
	if b.itemReference(present(b.encrypted)) {
		return true
	}
	switch b.kind {
	case "image", "document":
		value, _ := member(b.source, typeField)
		kind, _ := text(value)
		return kind == "url" || kind == fileField
	case "container_upload":
		return true
	case "input_image":
		return present(b.fileID) || remoteURL(b.imageURL)
	case "input_file":
		return present(b.fileID) || present(b.fileURL)
	case "image_url":
		return remoteURL(b.imageURL)
	case fileField:
		id, _ := member(b.file, "file_id")
		return present(id)
	}
	return false
}

// itemReference recognises a Responses input item that names a stored item
// by its id instead of carrying it: an item_reference, or any item with an
// id and nothing else but its type and status. A reasoning item replays
// stored reasoning by id unless it carries the encrypted reasoning itself.
func (b *contentBlock) itemReference(encrypted bool) bool {
	return b.kind == "item_reference" || b.kind == "reasoning" && !encrypted || b.named && !b.carries
}

func remoteURL(raw json.RawMessage) bool {
	if len(raw) > 0 && raw[0] == '{' {
		raw, _ = member(raw, "url")
	}
	address := bytes.TrimSpace(unquote(raw))
	for _, scheme := range []string{"http://", "https://"} {
		if len(address) >= len(scheme) && strings.EqualFold(string(address[:len(scheme)]), scheme) {
			return true
		}
	}
	return false
}

// providerTools reports whether a request enables tools that the provider
// runs itself. Their results become input the request bytes do not bound.
// Names match whatever their case, so a spelling the provider may accept
// never makes a call bounded.
func providerTools(body []byte) bool {
	c := cursor{data: body}
	if !isObject(body) || !c.enter('{') {
		return true // unreadable tools may be provider-run
	}
	for c.next() {
		key := string(c.key())
		value := c.skip()
		switch {
		case absent(value):
		case strings.EqualFold(key, "tools"):
			if providerTool(value) {
				return true
			}
		// Chat completions search the web with web_search_options.
		case strings.EqualFold(key, "mcp_servers"), strings.EqualFold(key, "container"),
			strings.EqualFold(key, "web_search_options"):
			return true
		}
	}
	return false
}

// providerTool reports whether a list of tools names one the provider runs,
// or cannot be read.
func providerTool(tools json.RawMessage) bool {
	c := cursor{data: tools}
	if !c.enter('[') {
		return true
	}
	for c.next() {
		if !c.enter('{') {
			if !absent(c.skip()) {
				return true
			}
			continue
		}
		for c.next() {
			named := strings.EqualFold(string(c.key()), typeField)
			value := c.skip()
			if !named || absent(value) {
				continue
			}
			kind, ok := text(value)
			if !ok || slices.ContainsFunc([]string{"web_search", "web_fetch", "file_search", "code_interpreter",
				"code_execution", "image_generation", "mcp"}, func(hosted string) bool { return strings.HasPrefix(kind, hosted) }) {
				return true
			}
		}
	}
	return false
}

// modelCall relays one admitted model response and settles its reservation.
type modelCall struct {
	h           *Handler
	ctx         context.Context
	w           http.ResponseWriter
	r           *http.Request
	e           audit.Event
	limits      sprooziv1alpha1.EndpointBudget
	reservation *budget.Reservation
	plan        reservationPlan
	body        []byte
	stream      bool

	cancelUpstream context.CancelFunc
	// stopRelay, while copy relays the body, ends the relay before end
	// records the call.
	stopRelay func()
	// checkOwner is set only in test builds (newOwnerCheck).
	checkOwner func()
	// headersSent is set once the provider's response headers are written
	// to the workload.
	headersSent bool
	diagnostic  *ResponseDiagnostic
	credential  string

	// startedAt times the estimate: when the request was fully written, as
	// the provider works from then, or when the response headers arrived if
	// the transport does not report the write. A call that does not stream
	// sends its headers only once generation has finished.
	startedAt time.Time
	written   atomic.Pointer[time.Time]
	visible   int64
	relayed   int
	// events reads a streamed response; nil when the call does not stream.
	events eventStream
	// phase is read and written only by the goroutine that owns the call
	// (end.go), so it has no lock.
	phase       callPhase
	passthrough bool
}

func (c *modelCall) now() time.Time {
	if c.h.Config.Now != nil {
		return c.h.Config.Now()
	}
	return time.Now()
}

// relay passes a successful provider response to the workload as it
// arrives. A streamed response is relayed one whole event at a time, so the
// gateway can end it with an error event; a JSON response is relayed as read.
func (c *modelCall) relay(resp *http.Response) {
	c.mark(eventAnswered)
	c.startedAt = c.now()
	if at := c.written.Load(); at != nil {
		c.startedAt = *at
	}
	c.e.UpstreamStatus = resp.StatusCode
	c.e.Model = requestModel(c.body)
	contentType := resp.Header.Get("Content-Type")
	if c.stream {
		var typeErr error
		c.events, typeErr = c.h.protocol.newStream(c.r.URL.Path, contentType)
		if typeErr != nil {
			c.observeFailure(typeErr.Error())
			c.end(ending{kind: endingUnsupported})
			return
		}
	}
	c.h.copyResponseHeaders(c.w.Header(), resp.Header)
	if c.stream && c.r.URL.Path == responsesPath && strings.TrimSpace(contentType) == "" {
		c.w.Header().Set("Content-Type", eventStreamMediaType)
	}
	c.w.WriteHeader(resp.StatusCode)
	c.headersSent = true
	if !c.flush() {
		c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
		return
	}
	c.copy(resp.Body)
}

func (c *modelCall) flush() bool {
	err := http.NewResponseController(c.w).Flush()
	return err == nil || errors.Is(err, http.ErrNotSupported)
}

func (c *modelCall) write(p []byte) bool {
	c.relayed += len(p)
	if _, err := c.w.Write(p); err != nil {
		return false
	}
	return c.flush()
}

type readResult struct {
	chunk []byte
	err   error
}

// copy relays the body until it ends, the call ends or the workload leaves.
// Every return follows end.
func (c *modelCall) copy(body io.Reader) {
	reads := make(chan readResult)
	stopped := make(chan struct{})
	go func() {
		for {
			buffer := make([]byte, readChunkBytes)
			n, err := body.Read(buffer)
			if n > 0 || err != nil {
				select {
				case reads <- readResult{buffer[:n], err}:
				case <-stopped:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	idleTimeout := c.h.Config.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	idle := time.NewTimer(idleTimeout)
	tick := time.NewTicker(time.Second)
	// stopRelay stops the timers, cancels the provider request and stops the
	// reader, in that order. end runs it after the charge and before the
	// record, so every exit records once the provider request is cancelled;
	// the deferred call does nothing then.
	var relayStopped bool
	c.stopRelay = func() {
		if relayStopped {
			return
		}
		relayStopped = true
		tick.Stop()
		idle.Stop()
		c.cancelUpstream()
		close(stopped)
	}
	defer func() { c.stopRelay(); c.stopRelay = nil }()
	var scanner eventScanner
	var buffered []byte
	for {
		select {
		case result := <-reads:
			idle.Reset(idleTimeout)
			if len(result.chunk) > 0 {
				var more bool
				if c.stream {
					more = c.relayEvents(&scanner, result.chunk)
				} else {
					more = c.relayJSON(&buffered, result.chunk)
				}
				if !more {
					return
				}
			}
			if result.err != nil {
				c.ended(result.err, &scanner, buffered)
				return
			}
		case <-tick.C:
			if why := c.overReservation(); c.stream && why != "" {
				c.cut(why)
				return
			}
		case <-idle.C:
			c.observeFailure("provider response was idle too long")
			c.end(ending{kind: endingInterrupted, reason: endUpstreamError})
			return
		case <-c.ctx.Done():
			c.interrupted(buffered)
			return
		}
	}
}

// interrupted ends a call that ended before its response did. A JSON body
// that had already arrived whole still settles from its usage, and still
// reaches a workload that is there to read it.
func (c *modelCall) interrupted(buffered []byte) {
	if !c.stream && !c.passthrough {
		reason := c.cancelReason()
		if usage, ok := c.jsonUsage(buffered); ok {
			if c.holdsJSON() {
				c.write(withholdJSON(buffered))
			}
			c.end(ending{kind: endingUsage, reason: reason, usage: usage})
			return
		}
	}
	c.end(ending{kind: endingInterrupted, reason: c.cancelReason()})
}

// cancelReason distinguishes the call's own deadline from a workload that
// cancelled, disconnected or lost its connection.
func (c *modelCall) cancelReason() string {
	if errors.Is(context.Cause(c.ctx), proxytransport.ErrModelCallDeadline) {
		return endDeadline
	}
	if errors.Is(context.Cause(c.ctx), errGatewayStopping) {
		return endGatewayRestart
	}
	return endClientCancelled
}

// ended ends a call whose response body ended or failed to read.
func (c *modelCall) ended(err error, scanner *eventScanner, buffered []byte) {
	if c.ctx.Err() != nil {
		c.interrupted(buffered)
		return
	}
	if !errors.Is(err, io.EOF) {
		c.observeFailure("provider response failed after its headers")
		c.end(ending{kind: endingInterrupted, reason: endUpstreamError})
		return
	}
	if c.stream {
		if rest := scanner.rest(); len(rest) > 0 {
			c.writeEvent(rest)
		}
		if c.phase == callSettled {
			c.end(ending{kind: endingRelayed})
			return
		}
		c.observeFailure("provider stream ended before its terminal event")
		c.end(ending{kind: endingInterrupted, reason: endUpstreamError})
		return
	}
	if c.passthrough {
		c.end(ending{kind: endingInterrupted, reason: endParseLimit})
		return
	}
	if c.holdsJSON() && !c.write(withholdJSON(buffered)) {
		c.interrupted(buffered)
		return
	}
	if usage, ok := c.jsonUsage(buffered); ok {
		c.end(ending{kind: endingUsage, reason: endCompleted, usage: usage})
		return
	}
	c.observeFailure("completed response omitted required token usage")
	c.end(ending{kind: endingInterrupted, reason: endUpstreamError})
}

// jsonUsage reads a whole JSON body's usage, reporting false when the body
// is incomplete or has no valid usage.
func (c *modelCall) jsonUsage(buffered []byte) (providerUsage, bool) {
	if c.diagnostic != nil {
		format := describeResponse(&http.Response{StatusCode: c.e.UpstreamStatus, Header: http.Header{}}, buffered, c.credential)
		c.diagnostic.BodyFormat, c.diagnostic.Events, c.diagnostic.TerminalEvent = format.BodyFormat, format.Events, format.TerminalEvent
		c.diagnostic.ErrorCode, c.diagnostic.ErrorParam, c.diagnostic.ErrorMessage = format.ErrorCode, format.ErrorParam, format.ErrorMessage
	}
	if c.h.protocol == anthropicProtocol {
		usage, err := decodeAnthropicUsage(buffered)
		if err != nil {
			return providerUsage{}, false
		}
		return providerUsage{usage: anthropicResponseUsage(usage), anthropic: usage}, true
	}
	usage, err := decodeUsage(buffered, c.r.URL.Path)
	if err != nil || invalidTokenUsage(usage, nil, c.limits) {
		return providerUsage{}, false
	}
	return providerUsage{usage: usage}, true
}

// holdsJSON reports whether a JSON response waits until it is whole. Under a
// gateway-held credential a failed OpenAI response carries the provider's
// error in a 200 answer, anywhere in the body, so it can be replaced only
// then. An Anthropic error is never in one.
func (c *modelCall) holdsJSON() bool {
	return c.h.protocol == openAIProtocol && c.h.withholds()
}

// relayJSON relays a JSON chunk as read and keeps the body for its usage. A
// held response is relayed once it ends, or from where it outgrows the
// parser.
func (c *modelCall) relayJSON(buffered *[]byte, chunk []byte) bool {
	c.visible += int64(len(chunk))
	if !c.passthrough {
		if len(*buffered)+len(chunk) > maxEventBytes {
			if c.holdsJSON() {
				chunk = append(*buffered, chunk...)
			}
			c.passthrough, *buffered = true, nil
		} else {
			*buffered = append(*buffered, chunk...)
			if c.holdsJSON() {
				return true
			}
		}
	}
	if !c.write(chunk) {
		c.interrupted(*buffered)
		return false
	}
	return true
}

// relayEvents relays each whole event in chunk. An event larger than the
// parser's bound turns the rest of the response into an unparsed relay.
func (c *modelCall) relayEvents(scanner *eventScanner, chunk []byte) bool {
	if c.passthrough || c.phase == callSettled && !c.h.withholds() {
		if !c.write(chunk) {
			c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
			return false
		}
		return true
	}
	scanner.add(chunk)
	for frame := scanner.next(); frame != nil; frame = scanner.next() {
		if len(frame) > maxEventBytes {
			return c.overflow(append(frame, scanner.rest()...))
		}
		if c.phase == callSettled {
			// What follows the terminal event charges nothing more, but can
			// still carry an error to withhold.
			if !c.writeEvent(frame) {
				c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
				return false
			}
			continue
		}
		if !c.relayEvent(frame) {
			return false
		}
		if c.phase == callSettled && !c.h.withholds() {
			// Relay whatever follows the terminal event unparsed.
			if rest := scanner.rest(); len(rest) > 0 && !c.write(rest) {
				c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
				return false
			}
			return true
		}
	}
	if scanner.pending() > maxEventBytes {
		return c.overflow(scanner.rest())
	}
	return true
}

// overflow relays the rest of a response unparsed once an event outgrew the
// parser's bound.
func (c *modelCall) overflow(rest []byte) bool {
	c.passthrough = true
	c.observeFailure(reasonParseLimit)
	if !c.write(rest) {
		c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
		return false
	}
	return true
}

// writeEvent relays one event as the provider sent it, or under a
// gateway-held credential with its error replaced.
func (c *modelCall) writeEvent(raw []byte) bool {
	if c.h.withholds() {
		if raw = withholdEvent(c.events, raw); raw == nil {
			return true
		}
	}
	return c.write(raw)
}

// relayEvent validates one event, then relays it unless the call must end.
func (c *modelCall) relayEvent(raw []byte) bool {
	frame := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if c.diagnostic != nil {
		c.diagnostic.observeFrame(frame, c.credential)
	}
	err := c.events.next(frame)
	c.visible = c.events.visibleBytes()
	if err != nil {
		// The provider's error event still reaches the workload. Under a
		// gateway-held credential, so does one for an event the gateway
		// cannot read.
		if c.h.withholds() && withholdEvent(c.events, raw) == nil {
			raw = c.events.errorEvent(nil)
		}
		c.writeEvent(raw)
		c.observeFailure(err.Error())
		c.end(ending{kind: endingInterrupted, reason: endUpstreamError})
		return false
	}
	if c.events.ended() {
		// The terminal event is relayed, then settles the call.
		ok := c.writeEvent(raw)
		c.settleCompleted()
		if !ok {
			c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
		}
		return ok
	}
	if why := c.overReservation(); why != "" {
		c.cut(why)
		return false
	}
	if !c.writeEvent(raw) {
		c.end(ending{kind: endingInterrupted, reason: endClientCancelled})
		return false
	}
	return true
}

// settleCompleted settles a stream that reached its terminal event. The
// rest of the response is relayed unparsed and charges nothing more.
func (c *modelCall) settleCompleted() {
	if err := c.settle(c.completion()); err != nil {
		c.h.logger().Error("Refused model call settlement", "runID", c.e.RunID, "runUID", c.e.RunUID,
			"error", err.Error())
	}
}

// completion is how a stream that reached its terminal event ends: with its
// usage, or interrupted when the usage is missing or invalid.
func (c *modelCall) completion() ending {
	usage, reason, err := c.events.completion(c.limits)
	if err != nil {
		c.observeFailure(err.Error())
		return ending{kind: endingInterrupted, reason: endUpstreamError}
	}
	return ending{kind: endingUsage, reason: reason, usage: usage}
}

// reported is the usage the stream has reported so far; a response
// that does not stream reports none before it ends.
func (c *modelCall) reported() (anthropicUsage, bool, bool) {
	if c.events != nil {
		return c.events.reported()
	}
	return anthropicUsage{}, false, false
}

func anthropicResponseUsage(usage anthropicUsage) responseUsage {
	input := usage.Total - usage.Output
	return responseUsage{Usage: &tokenUsage{TotalTokens: &usage.Total, PromptTokens: &input, CompletionTokens: &usage.Output}}
}

// cut ends a stream whose running estimate reached its reservation, or
// whose usage cannot be priced, for why: the workload receives the
// protocol's error event, the provider call is cancelled and the reservation
// is charged.
func (c *modelCall) cut(why string) {
	c.cancelUpstream()
	c.write([]byte(c.events.cutEvent()))
	c.observeFailure(why)
	c.end(ending{kind: endingCut, detail: why})
}

func (c *modelCall) observeFailure(reason string) {
	if c.diagnostic != nil && c.diagnostic.ValidationError == "" {
		c.diagnostic.ValidationError = reason
	}
}

// overReservation reports why an unbounded call must be cut, or "" when it
// runs on. It is cut when its observed usage reached what it reserved, in
// either limited dimension, or when, under a cost cap, that usage cannot be
// priced. Observed usage is the estimate's input plus the visible output
// bytes ÷ 4, or the output reported so far if that is more. The time floor
// prices only an interrupt. Usage the model's price
// has no rate for counts as reaching the reservation, because settlement and
// an interrupt charge it the whole reservation; read as free it would let the
// provider bill on past the cap. A bounded call is never cut: its reservation
// covers its input and the output bound the provider enforces, and usage
// above it settles as exceeded.
func (c *modelCall) overReservation() string {
	if c.reservation == nil || c.plan.bounded || c.phase != callRelaying || c.passthrough || !c.plan.sizable {
		return ""
	}
	heldUnits, heldCost := c.reservation.Held()
	units, cost, _, priced := c.usage(ceilDiv(c.visible, inputBytesPerToken, 1))
	switch {
	case !priced || c.reportedUsageUnpriced():
		return reasonUnpriced
	case (heldUnits > 0 && units >= heldUnits) || (heldCost > 0 && cost >= heldCost):
		return reasonBudgetCut
	}
	return ""
}

// estimate is E for a call interrupted now, before the reservation cap.
// Input is Anthropic's exact usage once the stream has reported it, and
// otherwise the request bytes divided by inputBytesPerToken. Output is the
// most of the visible output bytes, the elapsed time at R tokens per second
// and the output the provider has reported so far, which is a lower bound.
// Only output reported as the call's whole output, by a message_delta with a
// stop_reason, replaces the estimate. The estimate is never more than the
// request's output bound, but the reported output can be: the bound applies to
// each pass the provider makes, not to their sum.
func (c *modelCall) estimate() (units, costMicros int64, inputSource string, priced bool) {
	rate := c.h.Config.OutputTokensPerSecond
	if rate <= 0 {
		rate = DefaultOutputTokensPerSecond
	}
	elapsed := max(c.now().Sub(c.startedAt), 0)
	reported, _, finalOutput := c.reported()
	output := max(c.visible, ceilDiv(elapsed.Nanoseconds(), int64(time.Second), rate), reported.Output)
	if finalOutput {
		output = reported.Output
	}
	if c.plan.outputBound > 0 {
		output = min(output, c.plan.outputBound)
	}
	return c.usage(output)
}

// usage prices the call's input and the given output tokens, or the output
// reported so far if that is more. Input is Anthropic's exact usage once the
// stream has reported it, and otherwise the request bytes divided by
// inputBytesPerToken. Under a cost cap, priced is
// false when the cost cannot be computed: a non-zero count in a category the
// model's price has no rate for, or a cost too large to hold. The cost is
// then 0 and means nothing; callers charge such a call its whole reservation.
func (c *modelCall) usage(output int64) (units, costMicros int64, inputSource string, priced bool) {
	inputSource = inputFromRequest
	input := ceilDiv(int64(len(c.body)), inputBytesPerToken, 1)
	exact, exactInput, _ := c.reported()
	output = max(output, exact.Output)
	if exactInput {
		input, inputSource = exact.Input+exact.CacheRead+exact.CacheWrite5m+exact.CacheWrite1h, inputFromProvider
	}
	units = input + output
	if c.limits.MaxCostMicros <= 0 {
		return units, 0, inputSource, true
	}
	var err error
	if exactInput && c.h.Config.Pricing != nil {
		exact.Output = output
		costMicros, err = c.h.Config.Pricing.costAnthropic(requestModel(c.body), exact)
	} else {
		costMicros, err = c.h.price(requestModel(c.body)).Cost(
			price.Tokens{Category: price.Input, Count: input}, price.Tokens{Category: price.Output, Count: output})
	}
	return units, costMicros, inputSource, err == nil
}

// ceilDiv returns ceil(value × multiplier / divisor) for small non-negative values.
func ceilDiv(value, divisor, multiplier int64) int64 {
	product := new(big.Int).Mul(big.NewInt(value), big.NewInt(multiplier))
	quotient, remainder := new(big.Int).QuoRem(product, big.NewInt(divisor), new(big.Int))
	if remainder.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return 1<<63 - 1
	}
	return quotient.Int64()
}

// settleProvider settles the provider's reported usage. Usage above the
// reservation was already relayed: it is charged up to the reservation and
// the allowance, and audited as exceeded. Usage that cannot be priced under
// a cost cap is charged the whole reservation instead.
func (c *modelCall) settleProvider(usage responseUsage, anthropic anthropicUsage, reason string) {
	tokens := *usage.Usage.TotalTokens
	c.e.InputTokens, c.e.OutputTokens = splitTokens(usage.Usage)
	var cost int64
	if c.limits.MaxCostMicros > 0 {
		var err error
		if cost, err = c.h.providerCost(c.body, usage, anthropic); err != nil {
			c.chargeReservation(reason, reasonUnpriced)
			return
		}
	}
	c.e.EndReason = reason
	if c.reservation != nil {
		if err := c.reservation.Settle(tokens, cost); errors.Is(err, budget.ErrUsageExceeded) {
			c.e.EndReason = endExceeded
		} else if err != nil {
			c.h.settleFailed(&c.e, err)
			return
		}
	}
	c.e.UsageSource, c.e.TokensUsed = usageProvider, tokens
}

// settleInterrupted charges an interrupted call the estimate E, capped at its
// reservation, or the whole reservation when the request's input cannot be
// sized, an event outgrew the parser, or the usage reported or estimated has
// tokens that the model's price has no rate for, which is what a completed
// call is charged for them.
func (c *modelCall) settleInterrupted(reason string) {
	if c.passthrough {
		c.chargeReservation(endParseLimit, reasonParseLimit)
		return
	}
	if !c.plan.sizable {
		c.chargeReservation(reason, reasonUnsizable)
		return
	}
	if c.plan.providerRun {
		c.chargeReservation(reason, reasonProviderRun)
		return
	}
	units, cost, inputSource, priced := c.estimate()
	if !priced || c.reportedUsageUnpriced() {
		c.chargeReservation(reason, reasonUnpriced)
		return
	}
	heldUnits, heldCost := c.reservation.Held()
	if heldUnits > 0 {
		units = min(units, heldUnits)
	}
	if heldCost > 0 {
		cost = min(cost, heldCost)
	}
	c.e.EndReason = reason
	if c.reservation != nil {
		if err := c.reservation.Settle(units, cost); err != nil && !errors.Is(err, budget.ErrUsageExceeded) {
			c.h.settleFailed(&c.e, err)
			return
		}
	}
	c.h.logger().Info("Charged estimated model usage", "runID", c.e.RunID, "runUID", c.e.RunUID,
		"endReason", reason, "units", units, "costMicros", cost, "inputSource", inputSource,
		"visibleBytes", c.visible, "elapsed", max(c.now().Sub(c.startedAt), 0).String())
	c.e.UsageSource, c.e.EndReason, c.e.TokensUsed = usageEstimated, reason, units
}

// reportedUsageUnpriced reports whether a call under a cost cap has reported
// usage that the model's price cannot price: a non-zero count in a category
// with no rate. It asks costAnthropic, which settles a completed call, so the
// estimate and settlement cannot disagree about what is unpriced. The estimate
// has no rate to charge such usage at, so an interrupted call is charged its
// whole reservation, as a completed one is. Before message_start nothing is
// reported and the call is estimated.
func (c *modelCall) reportedUsageUnpriced() bool {
	if c.limits.MaxCostMicros <= 0 {
		return false
	}
	reported, exactInput, _ := c.reported()
	if !exactInput {
		return false
	}
	if c.h.Config.Pricing == nil {
		return true
	}
	_, err := c.h.Config.Pricing.costAnthropic(requestModel(c.body), reported)
	return err != nil
}

func (c *modelCall) chargeReservation(reason, why string) {
	c.e.UsageSource, c.e.EndReason = usageReservation, reason
	c.h.forfeit(&c.e, c.reservation, why)
}

// finish audits a call that was served, or that the workload left, once it
// has settled. Its tokens used are the ones its settlement recorded.
func (c *modelCall) finish() {
	if c.diagnostic != nil {
		c.diagnostic.BodyBytes = c.relayed
		if c.stream {
			c.diagnostic.BodyFormat = sseFormat
		}
	}
	c.h.auditModelSuccess(c.r.Context(), c.e, c.e.UpstreamStatus, c.e.TokensUsed, budget.FromContext(c.r.Context()), c.limits)
}

// eventScanner splits an event stream into whole events, keeping only the
// incomplete one. An event ends with an empty line, LF or CRLF.
type eventScanner struct {
	buffer  []byte
	scanned int
}

func (s *eventScanner) add(chunk []byte) { s.buffer = append(s.buffer, chunk...) }

func (s *eventScanner) pending() int { return len(s.buffer) }

// next returns the next whole event with its original bytes, or nil.
func (s *eventScanner) next() []byte {
	for i := max(s.scanned, 1); i < len(s.buffer); i++ {
		if s.buffer[i] != '\n' {
			continue
		}
		if s.buffer[i-1] == '\n' || (i >= 2 && s.buffer[i-1] == '\r' && s.buffer[i-2] == '\n') {
			frame := s.buffer[: i+1 : i+1]
			s.buffer, s.scanned = s.buffer[i+1:], 0
			return frame
		}
	}
	s.scanned = len(s.buffer)
	return nil
}

// rest returns and clears the bytes not yet returned as events.
func (s *eventScanner) rest() []byte {
	rest := s.buffer
	s.buffer, s.scanned = nil, 0
	return rest
}

// detachedWork refuses request options whose provider work the response does
// not carry or bound. A background response returns at once without usage
// while the provider runs the whole job, and n above 1 generates n outputs
// under one output bound.
func detachedWork(body []byte) error {
	if len(body) == 0 {
		return nil // model discovery has no body
	}
	if !isObject(body) {
		return errNotObject
	}
	if raw, _ := member(body, "background"); !absent(raw) && !isJSON(raw, "false") {
		return errors.New("background responses are not supported by the model gateway; " +
			"background must be omitted or the boolean false")
	}
	for _, key := range []string{"n", "best_of"} {
		if raw, _ := member(body, key); !absent(raw) && !numberIsOne(raw) {
			return fmt.Errorf("%s must be 1 (or omitted): the model gateway bounds one output per request; "+
				"send one request per output", key)
		}
	}
	return nil
}

// numberIsOne reports whether raw is a JSON number equal to 1, such as 1,
// 1.0 or 1e0. An exponent too large to evaluate cannot be 1 here.
func numberIsOne(raw json.RawMessage) bool {
	text := string(bytes.TrimSpace(raw))
	if !json.Valid(raw) || strings.HasPrefix(text, `"`) {
		return false
	}
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(text[i+1:])
		if err != nil || exponent < -400 || exponent > 400 {
			return false
		}
	}
	value, ok := new(big.Rat).SetString(text)
	return ok && value.Cmp(big.NewRat(1, 1)) == 0
}

func isJSON(raw json.RawMessage, values ...string) bool {
	return slices.Contains(values, string(bytes.TrimSpace(raw)))
}
