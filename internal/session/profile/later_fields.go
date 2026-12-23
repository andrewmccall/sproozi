package profile

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// laterFields are the answers' fields that came after v0.3.2, whose clients
// refuse an answer with a field they don't know: each as the object that holds
// it, empty for the answer itself, and its name there. A client names those it knows in knownFieldsHeader,
// and an answer to it leaves out the others (ADR 0083).
var laterFields = []string{"exit.lost", "checkpointInfo.interrupted", ".limited", observationWaiting}

// observationWaiting is why a visit waits for its sandbox. A client that knows it
// also knows CodeStartPending, and repeats a preparation that waits.
const observationWaiting = "observation.waiting"

const knownFieldsHeader = "Sproozi-Known-Fields"

// knownFields are the later fields that the request's client knows.
func knownFields(r *http.Request) []string {
	return strings.Split(r.Header.Get(knownFieldsHeader), ",")
}

// ForClient returns an encoded answer without the later fields that the
// request's client doesn't know. Every answer that can hold one passes here.
func ForClient(r *http.Request, encoded []byte) ([]byte, error) {
	known := knownFields(r)
	unknown := slices.DeleteFunc(slices.Clone(laterFields), func(field string) bool {
		return slices.Contains(known, field)
	})
	if len(unknown) == 0 {
		return encoded, nil
	}
	return withoutFields(encoded, "", unknown)
}

// withoutFields drops fields from value, which is held under name. It keeps
// every other byte of a value it doesn't have to change.
func withoutFields(value json.RawMessage, name string, fields []string) (json.RawMessage, error) {
	if len(value) == 0 {
		return value, nil
	}
	changed := false
	// within replaces a member with what is left of it.
	within := func(member json.RawMessage, name string) (json.RawMessage, error) {
		kept, err := withoutFields(member, name, fields)
		changed = changed || len(kept) != len(member)
		return kept, err
	}
	var err error
	switch value[0] {
	case '{':
		var object map[string]json.RawMessage
		if err = json.Unmarshal(value, &object); err != nil {
			return nil, err
		}
		for key, member := range object {
			if slices.Contains(fields, name+"."+key) {
				delete(object, key)
				changed = true
			} else if object[key], err = within(member, key); err != nil {
				return nil, err
			}
		}
		if changed {
			return json.Marshal(object)
		}
	case '[':
		var list []json.RawMessage
		if err = json.Unmarshal(value, &list); err != nil {
			return nil, err
		}
		for i, member := range list {
			if list[i], err = within(member, name); err != nil {
				return nil, err
			}
		}
		if changed {
			return json.Marshal(list)
		}
	}
	return value, nil
}
