package docker_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// localCapabilities is each kind of capability this machine's gateway serves.
var localCapabilities = []api.CapabilityKind{api.CapabilityModelInference, api.CapabilityKubernetesRead,
	api.CapabilityGitHubPullRequest, "mcp.docs"}

// newUnlimitedOwner is newOwner with every capability granted without a limit.
func newUnlimitedOwner(t *testing.T) *fixture {
	t.Helper()
	f := newOwner(t)
	if err := f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.config.NativeCapabilities = []api.CapabilityKind{api.CapabilityKubernetesRead, api.CapabilityGitHubPullRequest}
	f.config.Policy.Spec.AllowedCapabilities = localCapabilities
	f.config.Policy.Spec.Budgets = map[api.CapabilityKind]api.EndpointBudget{}
	f.launch.Allowances = map[string]session.Allowance{}
	for _, capability := range localCapabilities {
		f.config.Policy.Spec.Budgets[capability] = api.EndpointBudget{}
		f.launch.Allowances[string(capability)] = session.Allowance{}
	}
	var err error
	if f.owner, err = gatewaydocker.Open(f.config); err != nil {
		t.Fatal(err)
	}
	return f
}

// A session runs with no unit or cost limit for any capability, and its use
// of each is counted and sealed (ADR 0051).
func TestASessionMayRunWithoutAnyLimit(t *testing.T) {
	f := newUnlimitedOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	grant, err := f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	const calls = 250
	tracker := budget.NewTrackerWithLedger(f.ledger)
	for _, capability := range localCapabilities {
		limits, configured, err := grant.BudgetLimits(capability)
		if err != nil || !configured || limits != (api.EndpointBudget{}) {
			t.Fatalf("%s limits %+v configured %v err %v; want none", capability, limits, configured, err)
		}
		meter, err := grant.Meter(t.Context(), tracker, capability)
		if err != nil {
			t.Fatal(err)
		}
		for range calls {
			if err = meter.SpendRequest(t.Context()); err != nil {
				t.Fatalf("%s call: %v", capability, err)
			}
		}
	}
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	usage, err := f.owner.Seal(t.Context(), f.launch, f.instance)
	if err != nil {
		t.Fatal(err)
	}
	for _, capability := range localCapabilities {
		if used, ok := usage[string(capability)]; !ok || used.Units != calls {
			t.Fatalf("%s sealed %+v, want %d calls", capability, used, calls)
		}
	}
}

// A policy with a limit for any one capability refuses a launch without one,
// and an exhausted allowance is refused under a policy without limits.
func TestAnUnlimitedOwnerRefusesALimitItCannotKeep(t *testing.T) {
	for _, capability := range localCapabilities {
		t.Run(string(capability), func(t *testing.T) {
			f := newUnlimitedOwner(t)
			f.launch.Allowances[string(capability)] = session.Allowance{Units: session.Limit{Bounded: true}}
			if _, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
				t.Fatal("an exhausted allowance was initialized")
			}
			f.launch.Allowances[string(capability)] = session.Allowance{}
			if err := f.owner.Close(); err != nil {
				t.Fatal(err)
			}
			f.config.Policy.Spec.Budgets[capability] = api.EndpointBudget{MaxUnits: 1 << 40}
			var err error
			if f.owner, err = gatewaydocker.Open(f.config); err != nil {
				t.Fatal(err)
			}
			if _, err = f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
				t.Fatal("an unlimited allowance passed a policy with a limit")
			}
			if err = f.owner.Close(); err != nil {
				t.Fatal(err)
			}
			delete(f.config.Policy.Spec.Budgets, capability)
			if _, err = gatewaydocker.Open(f.config); err == nil {
				t.Fatal("a profile that states no ceiling for a capability opened")
			}
		})
	}
}

// A grant record that lost a limit does not authenticate: a missing limit is
// not read as none. One whose limit is used up authorises no call.
func TestAGrantRecordMissingALimitIsRefused(t *testing.T) {
	const whole = `"mcp.docs":{"units":{"bounded":false,"value":0},"costMicros":{"bounded":false,"value":0}}`
	for name, cut := range map[string]string{
		"units":     `"mcp.docs":{"costMicros":{"bounded":false,"value":0}}`,
		"value":     `"mcp.docs":{"units":{"bounded":false},"costMicros":{"bounded":false,"value":0}}`,
		"allowance": `"mcp.docs":{}`,
		"all":       `"mcp.docs":null`,
		"used up":   `"mcp.docs":{"units":{"bounded":true,"value":0},"costMicros":{"bounded":false,"value":0}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnlimitedOwner(t)
			token := f.initialized(t)
			if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
				t.Fatal(err)
			}
			if _, err := f.owner.Authenticate(t.Context(), token); err != nil {
				t.Fatalf("the whole record: %v", err)
			}
			path := filepath.Join(f.config.Directory, allocationID+".json")
			record, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(record), whole, cut, 1)
			if changed == string(record) {
				t.Fatalf("the record does not state the allowance: %s", record)
			}
			if err = testutil.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
			grant, err := f.owner.Authenticate(t.Context(), token)
			if err == nil {
				_, _, err = grant.BudgetLimits("mcp.docs")
			}
			if err == nil {
				t.Fatal("a record without the limit authorised calls")
			}
		})
	}
}
