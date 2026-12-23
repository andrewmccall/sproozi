package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/strictjson"
)

// Allowances are the limits a launch or a journal entry records for each
// granted capability. An allowance's zero value is no limit, so decoding
// refuses a record that leaves any part of a limit out: only a record that
// states it has no limit has none (ADR 0051). Every release has written them
// in full. A configuration, which a person writes, has its own check,
// CheckConfigured.
type Allowances map[string]Allowance

// allowancesDepth is the nesting of an Allowances document.
const allowancesDepth = 3

const jsonNull = "null"

func (a *Allowances) UnmarshalJSON(data []byte) error {
	type limit struct {
		Bounded *bool  `json:"bounded"`
		Value   *int64 `json:"value"`
	}
	var stated map[string]*struct {
		Units      *limit `json:"units"`
		CostMicros *limit `json:"costMicros"`
	}
	if err := strictjson.Decode(data, allowancesDepth, &stated); err != nil {
		return err
	}
	if stated == nil {
		*a = nil
		return nil
	}
	out := make(Allowances, len(stated))
	for name, s := range stated {
		if s == nil {
			return fmt.Errorf("session: the allowance for %q is missing", name)
		}
		for _, l := range []*limit{s.Units, s.CostMicros} {
			if l == nil || l.Bounded == nil || l.Value == nil {
				return fmt.Errorf("session: the allowance for %q leaves out a limit", name)
			}
		}
		out[name] = Allowance{Units: Limit{Bounded: *s.Units.Bounded, Value: *s.Units.Value},
			CostMicros: Limit{Bounded: *s.CostMicros.Bounded, Value: *s.CostMicros.Value}}
	}
	*a = out
	return nil
}

// CheckConfigured refuses a configuration document whose top-level allowances
// can be read two ways. Leaving a limit out, as {} does, is no limit
// (ADR 0051). A null, a value without "bounded" and a capability that appears
// twice may each have been meant as a limit, so none of them is no limit. It
// names the key; the document must already decode.
func CheckConfigured(document []byte) error {
	allowances, err := onlyMember(document, "allowances")
	if err != nil || allowances == nil {
		return err
	}
	var entries map[string]json.RawMessage
	if err := strictjson.Decode(allowances, allowancesDepth, &entries); err != nil {
		return fmt.Errorf("allowances: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		key := "allowances." + name
		if isNull(entries[name]) {
			return fmt.Errorf("%s: null is not an allowance; write {} for no limit, or leave %s out to forbid the capability", key, key)
		}
		var entry struct {
			Units      json.RawMessage `json:"units"`
			CostMicros json.RawMessage `json:"costMicros"`
		}
		if err := json.Unmarshal(entries[name], &entry); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if err := errors.Join(checkConfiguredLimit(key+".units", entry.Units),
			checkConfiguredLimit(key+".costMicros", entry.CostMicros)); err != nil {
			return err
		}
	}
	return nil
}

// onlyMember is document's top-level member name, or nil when it has none. It
// refuses a second one, which encoding/json would merge into the first; like
// encoding/json it ignores case.
func onlyMember(document []byte, name string) (json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(document))
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	var member json.RawMessage
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err = d.Decode(&value); err != nil {
			return nil, err
		}
		if text, _ := key.(string); strings.EqualFold(text, name) {
			if member != nil {
				return nil, fmt.Errorf("%s: appears twice; keep one", name)
			}
			member = value
		}
	}
	return member, nil
}

func checkConfiguredLimit(key string, data json.RawMessage) error {
	if len(data) == 0 {
		return nil
	}
	var limit struct {
		Bounded json.RawMessage `json:"bounded"`
		Value   json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &limit); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if isNull(data) || isNull(limit.Bounded) || isNull(limit.Value) || len(limit.Bounded) == 0 && len(limit.Value) != 0 {
		return fmt.Errorf(`%s: write "bounded": true with a positive "value" for a limit, or "bounded": false with "value": 0 for none`, key)
	}
	return nil
}

func isNull(data json.RawMessage) bool { return string(data) == jsonNull }
