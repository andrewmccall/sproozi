package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const jsonNull = "null"

// A request that can widen what the sandbox reaches passes only with the body
// that the harness was recorded sending (ADR 0098). The vendor serves more on
// some of these paths: the one that creates a remote session may also start
// work in another place, on another of the person's machines.

// errRemoteShape reports a request of another shape. It quotes nothing of it.
var errRemoteShape = errors.New("the request is not one that remote control is known to make")

// remoteShape checks a request's body, for the remote session that its path
// names, and returns what is sent in its place.
type remoteShape func(session string, body []byte) ([]byte, error)

// remoteField checks one member of an object.
type remoteField func(json.RawMessage) bool

// remoteObject reads data as one JSON object, without a member named twice
// or anything after it.
func remoteObject(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if open, err := d.Token(); err != nil || open != json.Delim('{') {
		return nil, errRemoteShape
	}
	members := map[string]json.RawMessage{}
	for d.More() {
		name, err := d.Token()
		key, ok := name.(string)
		if _, twice := members[key]; err != nil || !ok || twice {
			return nil, errRemoteShape
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, errRemoteShape
		}
		members[key] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, errRemoteShape
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errRemoteShape
	}
	return members, nil
}

// remoteMembers reads data as an object with every required member and no
// member outside required and optional.
func remoteMembers(data []byte, required, optional map[string]remoteField) (map[string]json.RawMessage, error) {
	members, err := remoteObject(data)
	if err != nil {
		return nil, err
	}
	for name := range required {
		if _, ok := members[name]; !ok {
			return nil, errRemoteShape
		}
	}
	for name, value := range members {
		check := required[name]
		if check == nil {
			check = optional[name]
		}
		if check == nil || !check(value) {
			return nil, errRemoteShape
		}
	}
	return members, nil
}

// remoteFixed passes an object with exactly these members.
func remoteFixed(required map[string]remoteField) remoteField {
	return func(v json.RawMessage) bool {
		_, err := remoteMembers(v, required, nil)
		return err == nil
	}
}

// remoteBool passes true or false.
func remoteBool(v json.RawMessage) bool { return string(v) == "true" || string(v) == "false" }

// remoteMaybe passes null, an empty list, or what item passes.
func remoteMaybe(item remoteField) remoteField {
	return func(v json.RawMessage) bool { return string(v) == jsonNull || string(v) == "[]" || item(v) }
}

// remoteList passes a list of 1 to most values that item passes.
func remoteList(most int, item remoteField) remoteField {
	return func(v json.RawMessage) bool {
		var items []json.RawMessage
		return json.Unmarshal(v, &items) == nil && len(items) > 0 && len(items) <= most &&
			!slices.ContainsFunc(items, func(i json.RawMessage) bool { return !item(i) })
	}
}

// remoteHeaders are the headers a request may carry, each with its form. Any
// other is left out: the harness works without it, and the vendor might read
// it as something nobody here knows about.
type remoteHeaders map[string]*regexp.Regexp

// keep returns the headers of source that a request may carry.
func (allowed remoteHeaders) keep(source http.Header) (http.Header, error) {
	kept := http.Header{}
	for name, form := range allowed {
		values := source.Values(name)
		if len(values) == 0 {
			continue
		}
		if len(values) != 1 || !form.MatchString(values[0]) {
			return nil, errRemoteShape
		}
		kept.Set(name, values[0])
	}
	if kept.Get(credentialHeader) == "" {
		return nil, errRemoteShape
	}
	return kept, nil
}

// remoteText passes a string that matches pattern, which bounds it.
func remoteText(pattern string) remoteField {
	matcher := regexp.MustCompile(`^(?:` + pattern + `)$`)
	return func(v json.RawMessage) bool {
		var text *string
		return json.Unmarshal(v, &text) == nil && text != nil && matcher.MatchString(*text)
	}
}

// remoteValue passes exactly this JSON value, as the harness writes it.
func remoteValue(want string) remoteField {
	return func(v json.RawMessage) bool { return string(v) == want }
}

const (
	remoteUUID = `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	// remoteLine is text a person reads, on one line.
	remoteLine = `[^\x00-\x1f\x7f]`
)

var (
	remoteEmpty = remoteFixed(nil)
	remoteID    = remoteText(remoteUUID)
)

// remoteNothing passes an empty object.
func remoteNothing(_ string, body []byte) ([]byte, error) {
	if !remoteEmpty(body) {
		return nil, errRemoteShape
	}
	return []byte("{}"), nil
}

// remoteRebuilt passes an object of these members, written again from them.
func remoteRebuilt(required, optional map[string]remoteField) remoteShape {
	return func(_ string, body []byte) ([]byte, error) {
		members, err := remoteMembers(body, required, optional)
		if err != nil {
			return nil, err
		}
		return json.Marshal(members)
	}
}

// claudeRemoteCreate makes a remote session for the conversation in this
// sandbox. Every member is fixed or a bounded string: none can name another
// environment or carry a prompt.
var claudeRemoteCreate = remoteRebuilt(map[string]remoteField{
	"title":  remoteText(remoteLine + `{1,512}`),
	"bridge": remoteEmpty,
	"tags":   remoteValue(`["remote-control-repl"]`),
	"config": remoteFixed(map[string]remoteField{
		"cwd": remoteText(`/` + remoteLine + `{0,1000}`), "model": remoteText(`[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,255}`)}),
}, map[string]remoteField{
	// Left out when the harness repeats a request that the vendor refused.
	"idempotency_key": remoteID,
})

// remoteReport passes what the harness reports about the remote session of its
// path: one JSON object with any members, so that a new one doesn't break a
// running session. It may not name another session or an environment.
func remoteReport(session string, body []byte) ([]byte, error) {
	members, err := remoteObject(body)
	if err != nil {
		return nil, err
	}
	if named, ok := members["session_id"]; ok && string(named) != `"`+session+`"` {
		return nil, errRemoteShape
	}
	if _, ok := members["environment_id"]; ok {
		return nil, errRemoteShape
	}
	return body, nil
}

const (
	// claudeRemoteCursor is the last event of the stream that the harness has.
	claudeRemoteCursor = "from_sequence_num"
	// remoteCursorHeader says the same again.
	remoteCursorHeader = "Last-Event-ID"
)

// claudeRemoteStream is the query that opens the event stream: what the
// harness can do, and once it has had an event, where to go on.
var claudeRemoteStream = map[string]*regexp.Regexp{
	"worker_capabilities": regexp.MustCompile(`^[A-Za-z0-9._,/-]{1,512}$`),
	claudeRemoteCursor:    regexp.MustCompile(`^[1-9][0-9]{0,19}$`),
}

// remoteQuery checks a query of these parameters and writes it again. The
// values of one given twice are checked together, joined with "&", which only
// the form of a repeated parameter has.
func remoteQuery(query string, allowed map[string]*regexp.Regexp) (url.Values, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return nil, errRemoteShape
	}
	for name, given := range values {
		if allowed[name] == nil || !allowed[name].MatchString(strings.Join(given, "&")) {
			return nil, errRemoteShape
		}
	}
	return values, nil
}
