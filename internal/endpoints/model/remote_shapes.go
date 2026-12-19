package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
)

// A remote-control body or query passes only in the shape that the harness
// was recorded sending (ADR 0098). The vendor serves more on some of these
// paths: the one that creates a remote session may also start work in another
// place, on another of the person's machines.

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

// remoteList passes a list whose every entry passes.
func remoteList(entry remoteField) remoteField {
	return func(v json.RawMessage) bool {
		var entries []json.RawMessage
		return json.Unmarshal(v, &entries) == nil && entries != nil &&
			!slices.ContainsFunc(entries, func(e json.RawMessage) bool { return !entry(e) })
	}
}

// remoteState passes an object of the harness's own: what it reports about
// the conversation, which Sproozi doesn't know the members of.
func remoteState(v json.RawMessage) bool {
	_, err := remoteObject(v)
	return err == nil
}

func remoteStateOrNull(v json.RawMessage) bool { return string(v) == "null" || remoteState(v) }

const (
	remoteUUID = `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	// remoteLine is text a person reads, on one line.
	remoteLine = `[^\x00-\x1f\x7f]`
)

var (
	remoteEmpty = remoteFixed(nil)
	remoteID    = remoteText(remoteUUID)
	// remoteEpoch numbers the lives of a remote session's worker.
	remoteEpoch  = func(v json.RawMessage) bool { return remoteNumber.Match(v) }
	remoteNumber = regexp.MustCompile(`^[0-9]{1,18}$`)
	remoteStatus = remoteText(`[a-z_]{1,32}`)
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
		var sent bytes.Buffer
		e := json.NewEncoder(&sent)
		// The conversation keeps its size.
		e.SetEscapeHTML(false)
		err = e.Encode(members)
		return sent.Bytes(), err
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

// claudeRemotePresence says that the harness is there, or no longer is.
func claudeRemotePresence(_ string, body []byte) ([]byte, error) {
	client := map[string]remoteField{"client_id": remoteID}
	for name, field := range map[string]remoteField{
		"connected_at": remoteText(`[0-9TZ:.-]{1,40}`), "clear": remoteValue("true")} {
		shape := map[string]remoteField{name: field}
		for k, v := range client {
			shape[k] = v
		}
		if sent, err := remoteRebuilt(shape, nil)("", body); err == nil {
			return sent, nil
		}
	}
	return nil, errRemoteShape
}

// claudeRemoteWorker is the state of the harness that the app shows.
var claudeRemoteWorker = remoteRebuilt(map[string]remoteField{"worker_epoch": remoteEpoch}, map[string]remoteField{
	"worker_status": remoteStatus, "connection_status": remoteStatus,
	"external_metadata": remoteState, "internal_metadata": remoteState, "requires_action_details": remoteStateOrNull})

// claudeRemoteEvents is the conversation as it goes on.
var claudeRemoteEvents = remoteRebuilt(map[string]remoteField{
	"worker_epoch": remoteEpoch,
	"events": remoteList(func(v json.RawMessage) bool {
		_, err := remoteMembers(v, map[string]remoteField{"payload": remoteState},
			map[string]remoteField{"historical": remoteValue("true")})
		return err == nil
	}),
}, nil)

// claudeRemoteDelivery reports what became of the app's prompts.
var claudeRemoteDelivery = remoteRebuilt(map[string]remoteField{
	"worker_epoch": remoteEpoch,
	"updates": remoteList(remoteFixed(map[string]remoteField{
		"event_id": remoteText(`[A-Za-z0-9_-]{1,128}`), "status": remoteStatus})),
}, nil)

// claudeRemoteHeartbeat names the remote session of its path again.
func claudeRemoteHeartbeat(session string, body []byte) ([]byte, error) {
	return remoteRebuilt(map[string]remoteField{"worker_epoch": remoteEpoch,
		"session_id": remoteText(regexp.QuoteMeta(session))}, nil)(session, body)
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

// remoteQuery checks a query of these parameters, each at most once, and
// writes it again.
func remoteQuery(query string, allowed map[string]*regexp.Regexp) (url.Values, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return nil, errRemoteShape
	}
	for name, given := range values {
		if allowed[name] == nil || len(given) != 1 || !allowed[name].MatchString(given[0]) {
			return nil, errRemoteShape
		}
	}
	return values, nil
}
