package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
)

const (
	anthropicMessagesPath = "/v1/messages"
	eventStreamMediaType  = "text/event-stream"
	anthropicOutputTokens = "output_tokens"
	cacheControlField     = "cache_control"
	// anthropicCompaction is the type of a summary's usage iteration and the
	// stop reason of a reply that is only a summary.
	anthropicCompaction = "compaction"
)

// anthropicUsage contains validated, disjoint token categories. Anthropic's
// ordinary input count excludes tokens read from or written to the cache.
// The counts are everything the provider bills for the call, including the
// passes it reports only in usage.iterations.
type anthropicUsage struct {
	Input, CacheRead, CacheWrite5m, CacheWrite1h, Output, Total int64
	// others are the parts of the counts that are not billed at the
	// requested model's rates; nil when there are none.
	others *[]anthropicModelUsage
	// incomplete is set when the counts cannot be all the call used, so they
	// are a lower bound and must not settle it.
	incomplete bool
}

// anthropicModelUsage is usage billed at another model's rates. The model is
// empty when the provider does not say whose rates apply, and then no price
// can price it.
type anthropicModelUsage struct {
	model string
	usage anthropicUsage
}

func validateAnthropicRequest(r *http.Request, body []byte, costCapped bool) error {
	if r.Method != http.MethodPost || r.URL.Path != anthropicMessagesPath ||
		(r.URL.RawQuery != "" && r.URL.RawQuery != "beta=true") {
		return fmt.Errorf("unsupported Anthropic operation")
	}
	if !isObject(body) {
		return fmt.Errorf("invalid Anthropic request")
	}
	if strings.TrimSpace(modelField(body)) == "" {
		return fmt.Errorf("anthropic: model is required")
	}
	bound, _ := member(body, maxTokensField)
	maxTokens, err := anthropicCount(bound, true)
	if err != nil || maxTokens <= 0 {
		return fmt.Errorf("positive Anthropic max_tokens is required")
	}
	if stream, ok := member(body, "stream"); ok {
		var streaming bool
		if absent(stream) || json.Unmarshal(stream, &streaming) != nil {
			return fmt.Errorf("invalid Anthropic stream selector")
		}
	}
	if !costCapped {
		return nil
	}
	if longContextBeta(r.Header) {
		return fmt.Errorf("anthropic: long-context beta has no administrator pricing")
	}
	for key, allowed := range map[string]string{serviceTierField: "standard_only", "speed": "standard", "inference_geo": "global"} {
		if raw, present := member(body, key); present {
			if value, ok := text(raw); !ok || value != allowed {
				return fmt.Errorf("anthropic: request has unsupported billable options")
			}
		}
	}
	for _, key := range []string{"container", "mcp_servers", "fallback"} {
		if _, present := member(body, key); present {
			return fmt.Errorf("anthropic: request has unsupported billable options")
		}
	}
	if tools, _ := member(body, "tools"); !absent(tools) {
		c := cursor{data: tools}
		if !c.enter('[') {
			return fmt.Errorf("invalid Anthropic tools")
		}
		for c.next() {
			tool := c.skip()
			if tool[0] != '{' {
				return fmt.Errorf("invalid Anthropic tools")
			}
			if raw, present := member(tool, typeField); present {
				if kind, _ := text(raw); kind != customToolType {
					return fmt.Errorf("anthropic: server tools have no administrator pricing")
				}
			}
		}
	}
	return validateAnthropicCacheControls(body)
}

// longContextBeta reports whether any anthropic-beta value selects the 1M
// token context window. Anthropic bills long-context requests at a premium
// rate that the administrator pricing table does not model, so a cost cap
// would price them at standard rates. Stock clients send other betas, such as
// interleaved thinking and tool streaming, that do not change token prices.
func longContextBeta(header http.Header) bool {
	for _, value := range header.Values("Anthropic-Beta") {
		for beta := range strings.SplitSeq(value, ",") {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(beta)), "context-1m") {
				return true
			}
		}
	}
	return false
}

// Inspect protocol metadata only. Tool input and JSON schemas may contain
// arbitrary keys named cache_control; those do not select provider caching.
// Names match whatever their case, so no spelling escapes the check.
func validateAnthropicCacheControls(body []byte) error {
	c := cursor{data: body}
	if !isObject(body) || !c.enter('{') {
		return fmt.Errorf("invalid Anthropic request")
	}
	for c.next() {
		var err error
		switch key := string(c.key()); {
		case strings.EqualFold(key, cacheControlField):
			err = validateAnthropicCacheControl(c.skip())
		case strings.EqualFold(key, systemField), strings.EqualFold(key, "tools"):
			err = validateAnthropicCacheBlocks(&c)
		case strings.EqualFold(key, messagesField):
			err = validateAnthropicMessages(&c)
		default:
			c.skip()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func validateAnthropicMessages(c *cursor) error {
	if !c.enter('[') {
		if absent(c.skip()) {
			return nil
		}
		return fmt.Errorf("invalid Anthropic request")
	}
	for c.next() {
		if !c.enter('{') {
			if absent(c.skip()) {
				continue
			}
			return fmt.Errorf("invalid Anthropic request")
		}
		for c.next() {
			if !strings.EqualFold(string(c.key()), contentField) {
				c.skip()
			} else if err := validateAnthropicCacheBlocks(c); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateAnthropicCacheControl(raw json.RawMessage) error {
	if absent(raw) {
		return nil
	}
	if raw[0] != '{' {
		return fmt.Errorf("invalid Anthropic cache control")
	}
	if ttl, present := member(raw, "ttl"); present {
		if value, _ := text(ttl); value != "5m" {
			return fmt.Errorf("anthropic: cache TTL is unsupported under cost caps")
		}
	}
	return nil
}

// validateAnthropicCacheBlocks reads the next value, which holds content
// blocks or tools. Only a tool result nests blocks, and its type can follow
// them, so what is wrong with nested blocks counts once the type is known.
func validateAnthropicCacheBlocks(c *cursor) error {
	if !c.enter('[') {
		if raw := c.skip(); absent(raw) || raw[0] == '"' {
			return nil
		}
		return fmt.Errorf("invalid Anthropic content blocks")
	}
	var invalid error
	for c.next() {
		if !c.enter('{') {
			if !absent(c.skip()) {
				invalid = fmt.Errorf("invalid Anthropic content blocks")
			}
			continue
		}
		var kind string
		var nested error
		for c.next() {
			switch key := string(c.key()); {
			case strings.EqualFold(key, typeField):
				raw := c.skip()
				var ok bool
				if kind, ok = text(raw); !ok && !absent(raw) {
					invalid = fmt.Errorf("invalid Anthropic content blocks")
				}
			case strings.EqualFold(key, cacheControlField):
				if err := validateAnthropicCacheControl(c.skip()); err != nil {
					invalid = err
				}
			case strings.EqualFold(key, contentField):
				nested = validateAnthropicCacheBlocks(c)
			default:
				c.skip()
			}
		}
		if kind == "tool_result" && nested != nil {
			invalid = nested
		}
	}
	return invalid
}

// decodeAnthropicUsage reads the usage of a whole Messages JSON response.
func decodeAnthropicUsage(body []byte) (anthropicUsage, error) {
	var message anthropicMessage
	if err := json.Unmarshal(body, &message); err != nil {
		return anthropicUsage{}, fmt.Errorf("invalid Anthropic response")
	}
	if !message.valid() || !validAnthropicStopReason(message.StopReason) {
		return anthropicUsage{}, fmt.Errorf("incomplete Anthropic message")
	}
	usage, err := parseAnthropicUsage(message.Usage)
	if err != nil {
		return anthropicUsage{}, err
	}
	return completeAnthropicUsage(usage)
}

type anthropicMessage struct {
	Type       string          `json:"type"`
	Role       string          `json:"role"`
	Model      string          `json:"model"`
	StopReason string          `json:"stop_reason"`
	Usage      json.RawMessage `json:"usage"`
}

func (m anthropicMessage) valid() bool {
	return m.Type == messageType && m.Role == "assistant" && strings.TrimSpace(m.Model) != ""
}

func validAnthropicStopReason(reason string) bool {
	switch reason {
	case "end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal", "model_context_window_exceeded",
		anthropicCompaction:
		return true
	default:
		return false
	}
}

func anthropicCount(raw json.RawMessage, required bool) (int64, error) {
	if !required && absent(raw) {
		return 0, nil
	}
	var value int64
	if absent(raw) || json.Unmarshal(raw, &value) != nil || value < 0 {
		return 0, fmt.Errorf("invalid Anthropic token count")
	}
	return value, nil
}

// parseAnthropicUsage reads a usage object. When it carries iterations, they
// are the record of what the call is billed for, and the usage is their sum.
func parseAnthropicUsage(raw json.RawMessage) (anthropicUsage, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return anthropicUsage{}, fmt.Errorf("anthropic: usage is required")
	}
	topLevel, err := parseAnthropicCounts(fields)
	if err != nil {
		return anthropicUsage{}, err
	}
	var iterations []map[string]json.RawMessage
	if entries, present := fields["iterations"]; present && json.Unmarshal(entries, &iterations) != nil {
		return anthropicUsage{}, fmt.Errorf("invalid Anthropic usage iterations")
	}
	if len(iterations) == 0 {
		// Every call has input, so a usage without any reports it elsewhere.
		topLevel.incomplete = topLevel.Total == 0
		return topLevel, nil
	}
	return sumAnthropicIterations(topLevel, iterations)
}

// sumAnthropicIterations adds up usage.iterations, one entry for each pass a
// model made. The top-level counts are the sum of some of the entries, so they
// are never added: they leave out compaction and advisor passes, and after a
// fallback they hold only the attempt that wrote the reply
// (platform.claude.com/docs/en/build-with-claude/compaction-threshold,
// .../build-with-claude/refusals-and-fallback and
// .../agents-and-tools/tool-use/advisor-tool). Entries that add up to less
// than the top level do not hold the whole call.
func sumAnthropicIterations(topLevel anthropicUsage, iterations []map[string]json.RawMessage) (anthropicUsage, error) {
	type entry struct{ kind, model string }
	entries := make([]entry, len(iterations))
	var compacted, fellBack bool
	for i, fields := range iterations {
		if json.Unmarshal(fields["type"], &entries[i].kind) != nil || entries[i].kind == "" {
			return anthropicUsage{}, fmt.Errorf("invalid Anthropic usage iteration")
		}
		if raw, present := fields["model"]; present && json.Unmarshal(raw, &entries[i].model) != nil {
			return anthropicUsage{}, fmt.Errorf("invalid Anthropic usage iteration")
		}
		compacted = compacted || entries[i].kind == anthropicCompaction
		fellBack = fellBack || entries[i].kind == "fallback_message"
	}
	var sum anthropicUsage
	var others []anthropicModelUsage
	for i, e := range entries {
		usage, err := parseAnthropicCounts(iterations[i])
		if err != nil {
			return anthropicUsage{}, err
		}
		if sum, err = addAnthropicUsage(sum, usage); err != nil {
			return anthropicUsage{}, err
		}
		switch e.kind {
		case anthropicCompaction:
			// The requested model writes the summary.
			continue
		case messageType:
			// Only after a fallback can another model have made the pass.
			// Otherwise a name is the requested model's resolved one, which
			// the administrator need not have priced.
			if !fellBack {
				continue
			}
		case "advisor_message", "fallback_message":
		default:
			// A kind added since is counted, but its rates are not known.
			e.model = ""
		}
		others = append(others, anthropicModelUsage{e.model, usage})
	}
	if len(others) > 0 {
		sum.others = &others
	}
	// A compaction entry of zeros is a summary the provider never started.
	sum.incomplete = sum.Total == 0 && !compacted
	if sum.CacheWrite5m+sum.CacheWrite1h < topLevel.CacheWrite5m+topLevel.CacheWrite1h {
		sum.CacheWrite5m, sum.CacheWrite1h, sum.incomplete = topLevel.CacheWrite5m, topLevel.CacheWrite1h, true
	}
	for _, count := range []struct{ sum, topLevel *int64 }{
		{&sum.Input, &topLevel.Input}, {&sum.CacheRead, &topLevel.CacheRead}, {&sum.Output, &topLevel.Output},
	} {
		if *count.sum < *count.topLevel {
			*count.sum, sum.incomplete = *count.topLevel, true
		}
	}
	return totalAnthropicUsage(sum)
}

// addAnthropicUsage adds the counts of two valid usages. A sum that
// overflows is negative, which totalAnthropicUsage refuses.
func addAnthropicUsage(a, b anthropicUsage) (anthropicUsage, error) {
	a.Input += b.Input
	a.CacheRead += b.CacheRead
	a.CacheWrite5m += b.CacheWrite5m
	a.CacheWrite1h += b.CacheWrite1h
	a.Output += b.Output
	return totalAnthropicUsage(a)
}

// completeAnthropicUsage refuses to settle a call on usage that cannot be all
// it used.
func completeAnthropicUsage(usage anthropicUsage) (anthropicUsage, error) {
	if usage.incomplete {
		return anthropicUsage{}, fmt.Errorf("incomplete Anthropic usage")
	}
	return totalAnthropicUsage(usage)
}

// parseAnthropicCounts reads the token counts that a usage object and each of
// its iterations carry.
func parseAnthropicCounts(fields map[string]json.RawMessage) (anthropicUsage, error) {
	var usage anthropicUsage
	for key, target := range map[string]*int64{
		"input_tokens": &usage.Input, anthropicOutputTokens: &usage.Output,
		"cache_read_input_tokens": &usage.CacheRead, "cache_creation_input_tokens": &usage.CacheWrite5m,
	} {
		value, err := anthropicCount(fields[key], key == "input_tokens" || key == anthropicOutputTokens)
		if err != nil {
			return anthropicUsage{}, err
		}
		*target = value
	}
	if rawCreation, present := fields["cache_creation"]; present && !absent(rawCreation) {
		var creation map[string]json.RawMessage
		if json.Unmarshal(rawCreation, &creation) != nil || creation == nil {
			return anthropicUsage{}, fmt.Errorf("invalid Anthropic cache creation")
		}
		fiveMinutes, err := anthropicCount(creation["ephemeral_5m_input_tokens"], true)
		if err != nil {
			return anthropicUsage{}, err
		}
		oneHour, err := anthropicCount(creation["ephemeral_1h_input_tokens"], true)
		if err != nil {
			return anthropicUsage{}, err
		}
		if _, present := fields["cache_creation_input_tokens"]; !present || fiveMinutes > math.MaxInt64-oneHour || fiveMinutes+oneHour != usage.CacheWrite5m {
			return anthropicUsage{}, fmt.Errorf("inconsistent Anthropic cache creation")
		}
		usage.CacheWrite5m, usage.CacheWrite1h = fiveMinutes, oneHour
	}
	return totalAnthropicUsage(usage)
}

func totalAnthropicUsage(usage anthropicUsage) (anthropicUsage, error) {
	usage.Total = 0
	for _, count := range []int64{usage.Input, usage.CacheRead, usage.CacheWrite5m, usage.CacheWrite1h, usage.Output} {
		if count < 0 || count > math.MaxInt64-usage.Total {
			return anthropicUsage{}, fmt.Errorf("anthropic: token usage overflow")
		}
		usage.Total += count
	}
	return usage, nil
}

type anthropicPhase uint8

const (
	anthropicBeforeMessage anthropicPhase = iota
	anthropicReadingMessage
	anthropicCompletedMessage
	anthropicStoppedMessage
)

// anthropicStream validates a Messages event stream one frame at a time, so
// the gateway can relay each frame as it arrives. It keeps the cumulative
// usage, which holds exact input usage from message_start onwards, and counts
// the bytes of visible output deltas.
type anthropicStream struct {
	usage   anthropicUsage
	fields  map[string]json.RawMessage
	phase   anthropicPhase
	visible int64
}

// next validates one frame, normalized to LF line endings.
func (s *anthropicStream) next(frame []byte) error {
	if bytes.Contains(frame, []byte("\r")) {
		return fmt.Errorf("invalid Anthropic event framing")
	}
	event, err := parseAnthropicFrame(frame)
	if err != nil {
		return err
	}
	if event == nil {
		return nil
	}
	if s.phase == anthropicStoppedMessage {
		return fmt.Errorf("invalid Anthropic event stream")
	}
	switch event.Type {
	case errorEventType:
		return fmt.Errorf("unsuccessful Anthropic event stream")
	case "message_start":
		if s.phase != anthropicBeforeMessage || !event.Message.valid() || event.Message.StopReason != "" {
			return fmt.Errorf("invalid Anthropic message start")
		}
		usage, err := parseAnthropicUsage(event.Message.Usage)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(event.Message.Usage, &s.fields); err != nil {
			return fmt.Errorf("invalid Anthropic start usage")
		}
		s.usage, s.phase = usage, anthropicReadingMessage
	case "message_delta":
		if s.phase != anthropicReadingMessage {
			return fmt.Errorf("unexpected Anthropic message delta")
		}
		updated, err := mergeAnthropicUsage(s.usage, s.fields, event.Usage)
		if err != nil {
			return err
		}
		s.usage = updated
		if event.Delta.StopReason != "" {
			if !validAnthropicStopReason(event.Delta.StopReason) {
				return fmt.Errorf("invalid Anthropic stop reason")
			}
			s.phase = anthropicCompletedMessage
		}
	case "message_stop":
		if s.phase != anthropicCompletedMessage {
			return fmt.Errorf("incomplete Anthropic message")
		}
		s.phase = anthropicStoppedMessage
	default:
		if event.Type != "ping" && s.phase != anthropicReadingMessage {
			return fmt.Errorf("unexpected Anthropic content event")
		}
		if event.Type == "content_block_delta" {
			s.visible += int64(len(event.Delta.Text) + len(event.Delta.PartialJSON) + len(event.Delta.Thinking))
		}
	}
	return nil
}

// inputReported reports whether the stream has supplied exact input usage.
// message_start does, except for a call whose input the provider counts only
// in iterations, such as a compaction, which it reports as zero until then.
func (s *anthropicStream) inputReported() bool { return s.usage.Total > s.usage.Output }

func (s *anthropicStream) stopped() bool { return s.phase == anthropicStoppedMessage }

// stoppedOutput reports whether a message_delta with a stop_reason has
// reported the call's whole output. An earlier message_delta reports only the
// output so far, and incomplete usage reports no more than a part of it.
func (s *anthropicStream) stoppedOutput() bool {
	return s.phase >= anthropicCompletedMessage && !s.usage.incomplete
}

func (s *anthropicStream) finish() (anthropicUsage, error) {
	if s.phase != anthropicStoppedMessage {
		return anthropicUsage{}, fmt.Errorf("anthropic: message stop is required")
	}
	return completeAnthropicUsage(s.usage)
}

// parseAnthropicFrame validates SSE framing and the agreement between the named
// event and JSON payload; a comment-only frame has no event.
type anthropicStreamEvent struct {
	Type    string           `json:"type"`
	Message anthropicMessage `json:"message"`
	Usage   json.RawMessage  `json:"usage"`
	Delta   struct {
		StopReason  string `json:"stop_reason"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
	} `json:"delta"`
}

func parseAnthropicFrame(frame []byte) (*anthropicStreamEvent, error) {
	var eventName string
	var data []string
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			if eventName != "" {
				return nil, fmt.Errorf("duplicate Anthropic event name")
			}
			eventName = strings.TrimSpace(string(line[6:]))
		case bytes.HasPrefix(line, []byte("data:")):
			data = append(data, strings.TrimPrefix(string(line[5:]), " "))
		case len(line) == 0, bytes.HasPrefix(line, []byte(":")), bytes.HasPrefix(line, []byte("id:")), bytes.HasPrefix(line, []byte("retry:")):
		default:
			return nil, fmt.Errorf("invalid Anthropic event framing")
		}
	}
	if len(data) == 0 {
		if eventName != "" {
			return nil, fmt.Errorf("anthropic: event data is required")
		}
		return nil, nil
	}
	var event anthropicStreamEvent
	if json.Unmarshal([]byte(strings.Join(data, "\n")), &event) != nil || event.Type == "" || event.Type != eventName {
		return nil, fmt.Errorf("invalid Anthropic event stream")
	}
	return &event, nil
}

// mergeAnthropicUsage preserves omitted counters and replaces supplied
// cumulative counts. Nullable optional delta counters mean no update; required
// output and all concrete counts remain strict and nondecreasing.
func mergeAnthropicUsage(previous anthropicUsage, retained map[string]json.RawMessage, raw json.RawMessage) (anthropicUsage, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return anthropicUsage{}, fmt.Errorf("anthropic: delta usage is required")
	}
	if _, err := anthropicCount(fields[anthropicOutputTokens], true); err != nil {
		return anthropicUsage{}, fmt.Errorf("invalid cumulative Anthropic output usage")
	}
	for key, value := range fields {
		if key != anthropicOutputTokens && absent(value) {
			continue
		}
		retained[key] = value
	}
	merged, err := json.Marshal(retained)
	if err != nil {
		return anthropicUsage{}, fmt.Errorf("invalid Anthropic delta usage")
	}
	updated, err := parseAnthropicUsage(merged)
	if err != nil || updated.Output < previous.Output || updated.Input < previous.Input || updated.CacheRead < previous.CacheRead ||
		updated.CacheWrite5m < previous.CacheWrite5m || updated.CacheWrite1h < previous.CacheWrite1h {
		return anthropicUsage{}, fmt.Errorf("invalid cumulative Anthropic usage")
	}
	return updated, nil
}
