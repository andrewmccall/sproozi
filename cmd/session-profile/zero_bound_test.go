package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A configured limit is a positive bound or none (ADR 0051). A bound of 0 is
// refused with what to write instead: a positive bound, or no entry at all to
// forbid the capability.
func TestAConfiguredZeroBoundSaysWhatToDoInstead(t *testing.T) {
	t.Parallel()
	zero := session.Limit{Bounded: true, Value: 0}
	for _, c := range []struct {
		allowance session.Allowance
		want      string
	}{
		{session.Allowance{Units: zero},
			`configuration "allowances" entry "model.inference" has units bounded at 0; ` +
				`a bound must be positive, and leaving the entry out forbids its capability`},
		{session.Allowance{Units: session.Limit{Bounded: true, Value: 5}, CostMicros: zero},
			`configuration "allowances" entry "model.inference" has costMicros bounded at 0; ` +
				`a bound must be positive; for no cost cap write it unbounded with value 0, ` +
				`and to forbid the capability leave the entry out`},
	} {
		config := validServerConfig()
		config.Allowances = map[string]session.Allowance{modelCapability: c.allowance}
		if err := validateConfig(config); err == nil || err.Error() != c.want {
			t.Errorf("%+v: %v, want %s", c.allowance, err, c.want)
		}
	}
}

// An executor's configuration file may leave any capability without a limit,
// in either form, and may set one. What may have been meant as a limit is
// refused (ADR 0051).
func TestAConfigurationMayLeaveAnyCapabilityUnlimited(t *testing.T) {
	t.Parallel()
	const unlimited = `{"units": {"bounded": false, "value": 0}, "costMicros": {"bounded": false, "value": 0}}`
	const five = `{"units": {"bounded": true, "value": 5}}`
	for allowances, refused := range map[string]string{
		`{"model.inference": {}}`:                                            "",
		`{"model.inference": ` + unlimited + `}`:                             "",
		`{"model.inference": {"costMicros": {"bounded": true, "value": 5}}}`: "",
		`{"model.inference": ` + five + `}`:                                  "",
		`{"model.inference": {}, "mcp.deepwiki": ` + five + `}`:              "",
		`{"model.inference": {}, "mcp.deepwiki": {}}`:                        "",
		`{"kubernetes.read": {}, "github.pull_request": ` + unlimited + `}`:  "",
		`{"network.egress": {}, "packages.install": {}}`:                     "",
		`{"model.inference": {}, "mcp.deepwiki": null}`:                      "mcp.deepwiki",
		`{"model.inference": {}, "mcp.deepwiki": {"units": null}}`:           "mcp.deepwiki",
		`{"mcp.deepwiki": {"units": {"value": 0}}}`:                          "mcp.deepwiki",
		`{"mcp.deepwiki": {"units": {"bounded": true, "value": 0}}}`:         "mcp.deepwiki",
		`{"model.inference": {"units": {"bounded": true, "value": 0}}}`:      "model.inference",
	} {
		config, err := json.Marshal(validServerConfig())
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(config, &fields); err != nil {
			t.Fatal(err)
		}
		fields["allowances"] = json.RawMessage(allowances)
		if config, err = json.Marshal(fields); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(testutil.PrivateDir(t), "profile.json")
		if err = os.WriteFile(path, config, 0o600); err != nil {
			t.Fatal(err)
		}
		read, err := readConfig(path)
		if err == nil {
			err = validateConfig(read)
		}
		if refused == "" {
			if err != nil {
				t.Errorf("%s: %v", allowances, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("%s: %v, want entry %q refused", allowances, err, refused)
		}
	}
}
