package model

import (
	"slices"
	"strings"
)

// operation is what the gateway knows about one model operation's request
// body to plan its reservation (ADR 0091): which fields bound its output and
// which content its bytes bound.
//
// A bounded reservation counts each request byte as at most one input token.
// That holds only for text: a provider bills an image, a PDF page, audio, a
// Responses reasoning item or the hidden prompt of an Anthropic-defined tool
// by its own rules, at up to tens of times its bytes. So the schema lists the
// content kinds that are text, and a request is bounded only when every content
// block, input item and tool entry it holds is one of them. Any other kind,
// including one added after this list was written, makes the call unbounded:
// it reserves all remaining capacity and runs alone. The list is closed on
// purpose, so a new provider kind can only make calls run alone, never let
// them overshoot together.
type operation struct {
	// outputBounds are the body fields that bound the operation's output. A
	// field another operation uses bounds nothing, because the provider does
	// not apply it to this one.
	outputBounds []string
	// content are the top-level fields that hold content.
	content []string
	// kinds maps each text content kind, by its type field, to the fields
	// that nest more content inside it, such as a tool result's content.
	kinds map[string][]string
	// untyped are the fields of an entry without a type, such as a message,
	// that hold content. refused are fields that, present on such an entry,
	// make the request unbounded, such as a reference to earlier audio.
	untyped, refused []string
	// tools are the tool types whose definitions are text in the body; "" is
	// a tool without a type.
	tools []string
	// toolPrompt is the hidden prompt a provider adds when a request carries
	// tools, in tokens, which a bounded reservation adds to the request
	// bytes. It is an estimate from published figures with headroom and can
	// go stale: a provider that adds more under-reserves each parallel
	// bounded call by the difference, which settles as exceeded.
	toolPrompt int64
}

// Anthropic publishes 286 to 804 tokens for its tool-use system prompt, by
// model and tool_choice
// (platform.claude.com/docs/en/agents-and-tools/tool-use/overview#pricing).
// OpenAI publishes no figure; function definitions are billed as input
// (developers.openai.com/api/docs/guides/function-calling), so the same
// allowance covers their formatting.
const toolPromptTokens = 1_000

// operations are the model operations by their inspected path.
//
// Anthropic thinking and redacted_thinking blocks count as text. The full
// reasoning travels inline, encrypted in a thinking block's signature or a
// redacted block's data, and a replayed block is billed as input
// (platform.claude.com/docs/en/build-with-claude/thinking). The bound assumes
// that encrypted content is at least one byte per billed token, which the
// provider does not state (ADR 0091).
var operations = map[string]operation{
	anthropicMessagesPath: {
		outputBounds: []string{maxTokensField},
		content:      []string{systemField, messagesField},
		kinds: map[string][]string{"text": nil, "tool_use": nil, "tool_result": {contentField},
			"thinking": nil, "redacted_thinking": nil},
		untyped:    []string{contentField},
		tools:      []string{"", customToolType},
		toolPrompt: toolPromptTokens,
	},
	responsesPath: {
		outputBounds: []string{"max_output_tokens"},
		content:      []string{"instructions", "input"},
		kinds: map[string][]string{messageType: {contentField}, "input_text": nil, "output_text": nil, refusalType: nil,
			"function_call": nil, "function_call_output": {outputField}, "custom_tool_call": nil,
			"custom_tool_call_output": {outputField}},
		untyped:    []string{contentField},
		tools:      []string{functionType, customToolType},
		toolPrompt: toolPromptTokens,
	},
	chatCompletionsPath: {
		outputBounds: []string{"max_completion_tokens", maxTokensField},
		content:      []string{messagesField},
		kinds:        map[string][]string{"text": nil, refusalType: nil, functionType: nil},
		untyped:      []string{contentField, "tool_calls"},
		refused:      []string{"audio"},
		tools:        []string{functionType, customToolType},
		toolPrompt:   toolPromptTokens,
	},
}

// textSized reports whether every content entry and tool of the request is
// a kind the operation's schema lists as text, and whether it carries tools.
func (o operation) textSized(request []byte) (sized, tools bool) {
	for _, key := range o.content {
		content, _ := member(request, key)
		if !o.textContent(&cursor{data: content}) {
			return false, false
		}
	}
	entries, _ := member(request, "tools")
	if absent(entries) {
		return true, false
	}
	c := cursor{data: entries}
	if !c.enter('[') {
		return false, false
	}
	for c.next() {
		tool := c.skip()
		value, typed := member(tool, typeField)
		kind, named := text(value)
		if tool[0] != '{' || typed && !named || !slices.Contains(o.tools, kind) {
			return false, false
		}
		tools = true
	}
	return true, tools
}

// textContent reads the next value, which holds content, and reports whether
// all of it is text. A block's type can follow the fields it decides about,
// so a nested field that is not text counts once the type is known.
func (o operation) textContent(c *cursor) bool {
	if c.enter('[') {
		sized := true
		for c.next() {
			sized = o.textContent(c) && sized
		}
		return sized
	}
	if !c.enter('{') {
		// A string, number, boolean or null is text, or a field the schema
		// does not read as content, such as a tool call's input.
		c.skip()
		return true
	}
	var kind string
	var typed, refused bool
	var unsized []string
	for c.next() {
		switch key := string(c.key()); {
		case key == typeField:
			kind, _ = text(c.skip())
			typed = true
		case slices.Contains(o.refused, key):
			refused = !absent(c.skip()) || refused
		case o.nests(key):
			if !o.textContent(c) {
				unsized = append(unsized, strings.Clone(key))
			}
		default:
			c.skip()
		}
	}
	nested := o.untyped
	if typed {
		var known bool
		if nested, known = o.kinds[kind]; !known {
			return false
		}
	} else if refused {
		return false
	}
	return !slices.ContainsFunc(unsized, func(key string) bool { return slices.Contains(nested, key) })
}

// nests reports whether some kind of entry holds content in the field.
func (o operation) nests(key string) bool {
	if slices.Contains(o.untyped, key) {
		return true
	}
	for _, nested := range o.kinds {
		if slices.Contains(nested, key) {
			return true
		}
	}
	return false
}
