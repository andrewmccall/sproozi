package model

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/modelauth"
)

// Under a gateway-held credential a provider's error text describes the
// administrator's account: OpenAI's rate-limit message names the organisation
// and its model-access message the project. So the sandbox receives the
// provider's status and the fields a client acts on, with a message the
// gateway writes (ADR 0076). The administrator reads the provider's own
// message in the response diagnostics.

// withholds reports whether the credential is the gateway's, so that a
// provider error must not reach the sandbox as written. A harness's own
// sign-in learns only about its own account.
func (h *Handler) withholds() bool {
	return h.Config.ProviderAuth != nil && h.Config.ProviderAuth.Mode() != modelauth.WorkloadMode
}

var (
	// errorToken is a type or code such as rate_limit_exceeded: a few short
	// lower-case words. Account identifiers do not fit it, because they hold
	// a hyphen, a capital or a word of more than 20 characters.
	errorToken = regexp.MustCompile(`^[a-z][a-z0-9]{0,19}(_[a-z0-9]{1,20}){0,7}$`)
	// errorParam is a request field's path, such as input[3].content[0].type.
	errorParam = regexp.MustCompile(`^[a-z][a-z0-9]{0,19}(_[a-z0-9]{1,20}){0,7}(\[\d{1,6}\]|\.[a-z][a-z0-9]{0,19}(_[a-z0-9]{1,20}){0,7})*$`)
	// errorDelay is the wait that Codex reads out of a rate limit's message.
	errorDelay = regexp.MustCompile(`(?i)try again in\s*(\d{1,6}(?:\.\d{1,6})?)\s*(ms|seconds?|s)\b`)
	// errorOverflow is how the providers say that a request is too long.
	errorOverflow = regexp.MustCompile(`(?i)exceeds the context window|maximum context length|exceeds the limit of \d`)
)

const (
	withheldMessage = "the model provider rejected the request; the gateway withholds the provider's message"
	// overflowMessage holds the words OpenCode recognises a full context by.
	overflowMessage = "the request exceeds the context window of the model"
	// badImageMessage is the provider's fixed sentence, which Codex matches.
	badImageMessage = "The image data you provided does not represent a valid image"
)

// withheldError is a provider error as the sandbox receives it.
type withheldError struct {
	Message string  `json:"message"`
	Type    *string `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
	// When a ChatGPT plan's usage limit resets.
	ResetsAt        *int64 `json:"resets_at,omitempty"`
	ResetsInSeconds *int64 `json:"resets_in_seconds,omitempty"`
}

// withholdError keeps from a provider's error object the fields a client acts
// on, each only in the plain form its kind takes.
func withholdError(provider json.RawMessage) withheldError {
	token := func(name string, form *regexp.Regexp) *string {
		raw, _ := member(provider, name)
		if value, ok := text(raw); ok && len(value) <= 128 && form.MatchString(value) {
			return &value
		}
		return nil
	}
	count := func(name string) *int64 {
		raw, _ := member(provider, name)
		var value *int64
		if json.Unmarshal(raw, &value) != nil {
			return nil
		}
		return value
	}
	e := withheldError{Type: token(typeField, errorToken), Param: token("param", errorParam), Code: token("code", errorToken),
		ResetsAt: count("resets_at"), ResetsInSeconds: count("resets_in_seconds")}
	raw, stated := member(provider, "message")
	if !stated {
		raw = provider // an error can be only its text
	}
	message, _ := text(raw)
	switch {
	case e.Code != nil && (*e.Code == "context_length_exceeded" || *e.Code == "model_max_prompt_tokens_exceeded"),
		errorOverflow.MatchString(message):
		e.Message = overflowMessage
	case strings.Contains(message, badImageMessage):
		e.Message = badImageMessage
	default:
		e.Message = withheldMessage
	}
	if delay := errorDelay.FindStringSubmatch(message); delay != nil {
		e.Message += ". Please try again in " + delay[1] + strings.ToLower(delay[2]) + "."
	}
	return e
}

// providerError is the error object of a provider's JSON: its error, the
// detail the ChatGPT backend sends, or the whole value.
func providerError(body []byte) json.RawMessage {
	for _, name := range []string{errorField, "detail"} {
		if raw, _ := member(body, name); !absent(raw) {
			return raw
		}
	}
	return body
}

// withholdAnswer is the body the sandbox receives for a provider's non-2xx
// answer, whatever the provider sent.
func withholdAnswer(body []byte) []byte {
	if !isObject(body) {
		body = nil
	}
	return marshalError(map[string]any{errorField: withholdError(providerError(body))})
}

// withholdJSON is the body the sandbox receives for a whole 2xx JSON answer:
// the provider's own, with the error of a failed response replaced. A body
// the gateway cannot read is replaced whole.
func withholdJSON(body []byte) []byte {
	if !isObject(body) {
		return withholdAnswer(nil)
	}
	return replaceError(body)
}

// replaceError replaces the error member of an object, if it has one.
func replaceError(object []byte) []byte {
	start, end := memberSpan(object, errorField)
	if absent(object[start:end]) {
		return object
	}
	return slices.Concat(object[:start], marshalError(withholdError(object[start:end])), object[end:])
}

// withholdEvent is what the sandbox receives for one event of a stream: the
// provider's own bytes, or the event with its error replaced. It returns
// nothing for bytes it cannot read as an event.
func withholdEvent(stream eventStream, raw []byte) []byte {
	var kept [][]byte
	var data []byte
	for line := range bytes.SplitSeq(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(line[len("data:"):], []byte(" "))...)
		case len(line) == 0:
		case line[0] == ':', bytes.HasPrefix(line, []byte("event:")), bytes.HasPrefix(line, []byte("id:")),
			bytes.HasPrefix(line, []byte("retry:")):
			kept = append(kept, line)
		default:
			return nil
		}
	}
	if len(data) == 0 || string(data) == "[DONE]" {
		return raw
	}
	if !isObject(data) {
		return nil
	}
	kind, _ := member(data, typeField)
	failure, _ := member(data, errorField)
	if name, _ := text(kind); name == errorEventType || !absent(failure) {
		return stream.errorEvent(data)
	}
	start, end := memberSpan(data, "response")
	if failure, _ = member(data[start:end], errorField); absent(failure) {
		return raw
	}
	// A line break in JSON is only white space, so the event fits one line.
	replaced := slices.Concat(data[:start], replaceError(data[start:end]), data[end:])
	kept = append(kept, append([]byte("data: "), bytes.ReplaceAll(replaced, []byte("\n"), nil)...))
	return append(bytes.Join(kept, []byte("\n")), "\n\n"...)
}

// errorEvent is an OpenAI error event with the fields to keep of the
// provider's event. OpenAI holds them in the event itself or in an error
// object, and clients read both.
func (s *responsesStream) errorEvent(provider []byte) []byte {
	e := withholdError(providerError(provider))
	if nested, _ := member(provider, errorField); !absent(nested) {
		return sseError(map[string]any{typeField: errorEventType, errorField: e})
	}
	kind := errorEventType
	e.Type = &kind
	return sseError(e)
}

// errorEvent is an Anthropic error event with the type the provider gave.
func (s *anthropicStream) errorEvent(provider []byte) []byte {
	e, kind := withholdError(providerError(provider)), "api_error"
	if e.Type != nil && *e.Type != errorEventType {
		kind = *e.Type
	}
	return sseError(map[string]any{typeField: errorEventType, errorField: map[string]string{typeField: kind, "message": e.Message}})
}

func sseError(event any) []byte {
	return slices.Concat([]byte("event: error\ndata: "), marshalError(event), []byte("\n\n"))
}

func marshalError(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []byte(`{}`) // unreachable: every value is a string, a number or null
	}
	return encoded
}
