package session

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
)

const statedNone = `{"bounded":false,"value":0}`

// A recorded allowance has no limit only when the record states it. One that
// leaves out any part of a limit, as a damaged or partly written record may,
// does not decode, for any capability (ADR 0051).
func TestARecordedAllowanceMustStateItsLimits(t *testing.T) {
	t.Parallel()
	for _, capability := range []string{"model.inference", "kubernetes.read", "mcp.docs"} {
		for name, allowance := range map[string]string{
			"empty":              `{}`,
			"null":               `null`,
			"no units":           `{"costMicros":` + statedNone + `}`,
			"no cost":            `{"units":` + statedNone + `}`,
			"null units":         `{"units":null,"costMicros":` + statedNone + `}`,
			"empty units":        `{"units":{},"costMicros":` + statedNone + `}`,
			"units no bounded":   `{"units":{"value":0},"costMicros":` + statedNone + `}`,
			"units no value":     `{"units":{"bounded":false},"costMicros":` + statedNone + `}`,
			"units null bounded": `{"units":{"bounded":null,"value":0},"costMicros":` + statedNone + `}`,
			"repeated units":     `{"units":{"bounded":true,"value":5},"units":` + statedNone + `,"costMicros":` + statedNone + `}`,
			"unknown limit":      `{"units":` + statedNone + `,"costMicros":` + statedNone + `,"calls":5}`,
		} {
			var l Launch
			if err := json.Unmarshal([]byte(`{"allowances":{"`+capability+`":`+allowance+`}}`), &l); err == nil {
				t.Errorf("%s %s decoded as %+v", capability, name, l.Allowances)
			}
			for _, field := range []string{"ceiling", "remaining"} {
				var r Record
				if err := json.Unmarshal([]byte(`{"`+field+`":{"`+capability+`":`+allowance+`}}`), &r); err == nil {
					t.Errorf("a journal's %s: %s %s decoded as %+v", field, capability, name, r)
				}
			}
		}
	}
	var l Launch
	if err := json.Unmarshal([]byte(`{"allowances":null}`), &l); err != nil || validateAllowance(l.Allowances) == nil {
		t.Errorf("null allowances: %v, and their check passed: %+v", err, l.Allowances)
	}
}

// Every allowance a release has written, in full, reads back as it was.
func TestARecordedAllowanceReadsBackAsWritten(t *testing.T) {
	t.Parallel()
	written := Allowances{"model.inference": {}, "kubernetes.read": {Units: Limit{Bounded: true}},
		"mcp.docs": {Units: Limit{Bounded: true, Value: 5}, CostMicros: Limit{Bounded: true, Value: 7}}}
	data, err := json.Marshal(Launch{Allowances: written})
	if err != nil {
		t.Fatal(err)
	}
	var read Launch
	if err = json.Unmarshal(data, &read); err != nil || !maps.Equal(read.Allowances, written) {
		t.Fatalf("read %+v %v from %s", read.Allowances, err, data)
	}
}

// Only a valid allowance has a ceiling: one used up would read as the zero
// that is no limit.
func TestAnExhaustedAllowanceHasNoCeiling(t *testing.T) {
	t.Parallel()
	five, spent := Limit{Bounded: true, Value: 5}, Limit{Bounded: true}
	for a, want := range map[Allowance]api.EndpointBudget{
		{}: {}, {Units: five}: {MaxUnits: 5}, {CostMicros: five}: {MaxCostMicros: 5},
	} {
		if ceiling, ok := a.Ceiling(); !ok || ceiling != want {
			t.Errorf("%+v: ceiling %+v %t, want %+v", a, ceiling, ok, want)
		}
	}
	for _, a := range []Allowance{{Units: spent}, {CostMicros: spent}, {Units: five, CostMicros: spent},
		{Units: Limit{Value: 5}}, {Units: Limit{Bounded: true, Value: -1}}} {
		if ceiling, ok := a.Ceiling(); ok {
			t.Errorf("%+v has the ceiling %+v", a, ceiling)
		}
	}
}

// A configured allowance has no limit when it says so or leaves the limit
// out. One that may have been meant as a limit is refused by its key.
func TestAnUnclearConfiguredAllowanceIsRefused(t *testing.T) {
	t.Parallel()
	const five = `{"bounded":true,"value":5}`
	for allowances, refused := range map[string]string{
		`{"mcp.docs":{}}`:                                         "",
		`{"mcp.docs":{"units":{}}}`:                               "",
		`{"mcp.docs":{"units":{"bounded":false}}}`:                "",
		`{"mcp.docs":{"units":` + statedNone + `}}`:               "",
		`{"mcp.docs":{"units":` + five + `}}`:                     "",
		`{"mcp.docs":null}`:                                       "allowances.mcp.docs:",
		`{"mcp.docs":{"units":null}}`:                             "allowances.mcp.docs.units:",
		`{"mcp.docs":{"units":{"value":0}}}`:                      "allowances.mcp.docs.units:",
		`{"mcp.docs":{"units":{"bounded":null,"value":0}}}`:       "allowances.mcp.docs.units:",
		`{"mcp.docs":{"units":{"bounded":false,"value":null}}}`:   "allowances.mcp.docs.units:",
		`{"mcp.docs":{"costMicros":{"value":0}}}`:                 "allowances.mcp.docs.costMicros:",
		`{"mcp.docs":{"units":` + five + `},"mcp.docs":{}}`:       "allowances:",
		`{"mcp.docs":{"units":` + five + `,"Units":{}}}`:          "allowances:",
		`{"model.inference":{},"kubernetes.read":{"units":null}}`: "allowances.kubernetes.read.units:",
	} {
		err := CheckConfigured([]byte(`{"allowances":` + allowances + `}`))
		if refused == "" && err != nil || refused != "" && (err == nil || !strings.HasPrefix(err.Error(), refused)) {
			t.Errorf("%s: %v, want refused by %q", allowances, err, refused)
		}
	}
	for _, second := range []string{"allowances", "Allowances"} {
		document := `{"allowances":{"mcp.docs":{"units":` + five + `}},"model":"m","` + second + `":{"mcp.docs":{}}}`
		if err := CheckConfigured([]byte(document)); err == nil {
			t.Errorf("a second %s was accepted", second)
		}
	}
	if err := CheckConfigured([]byte(`{}`)); err != nil {
		t.Errorf("no allowances: %v", err)
	}
}
