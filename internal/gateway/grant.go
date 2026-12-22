package gateway

import (
	"context"
	"errors"
	"maps"
	"slices"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/harness"
	"k8s.io/apimachinery/pkg/api/equality"
)

var ErrTokenInvalid = errors.New("gateway: token invalid or expired")
var ErrGrantRevoked = errors.New("gateway: execution grant revoked")
var ErrBudgetUnavailable = errors.New("gateway: budget accounting unavailable")

// errAllocationDenied is a managed allocation the grant does not hold, or
// holds exhausted.
var errAllocationDenied = spendError{kind: ErrRefusedBudget, err: errors.New("gateway: allocation denied")}

const (
	BackendKubernetes = "kubernetes"
	BackendDocker     = "docker"
)

// Reference identifies the execution or authenticated subject in its owning
// backend. UID is immutable; names alone do not establish authority.
type Reference struct {
	Backend, Namespace, Name, UID string
}

type PolicySnapshot struct {
	Name, UID  string
	Generation int64
	Spec       api.AgentPolicySpec
}

type TemplateSnapshot struct {
	Name, UID  string
	Generation int64
	Spec       api.AgentTemplateSpec
}

// Allocation is issued by the execution owner, never supplied by the workload.
// A zero monetary ceiling is unbounded; zero units cannot express an allocation.
type Allocation struct {
	AccountKey string
	Ceiling    api.EndpointBudget
	Exhausted  bool
}

// ExecutionGrant contains resolved authorization snapshots, without requiring
// a Kubernetes AgentRun for other execution backends.
type ExecutionGrant struct {
	Execution Reference
	Authority Reference
	// Sandbox is the sandbox the authenticated token was issued to, for a
	// backend that binds tokens to one: the sandbox Pod on Kubernetes.
	// Revalidation keeps the grant only while it is still the execution's
	// sandbox.
	Sandbox      Reference
	Policy       PolicySnapshot
	Template     TemplateSnapshot
	Capabilities []api.CapabilityKind
	Managed      bool
	// RemoteName is the name a managed session has in its vendor's list while
	// remote control is on, or empty if it can't be switched on (ADR 0098).
	RemoteName string
	// Harness is the harness a managed session is registered for. The shared
	// gateway sets it, since it serves every provider; a Docker session's own
	// gateway serves only its harness's.
	Harness     harness.NativeKind
	Allocations map[api.CapabilityKind]Allocation
}

func (g *ExecutionGrant) Validate() error {
	if g == nil || g.Execution.Backend == "" || g.Execution.UID == "" || g.Policy.Name == "" || g.Template.Name == "" {
		return ErrTokenInvalid
	}
	if g.Managed {
		for _, cap := range g.Capabilities {
			a, ok := g.Allocations[cap]
			if !ok || a.AccountKey == "" || !CeilingValid(cap, a.Ceiling) {
				return ErrTokenInvalid
			}
		}
	}
	return nil
}

// Permits reports whether both the execution and its live policy grant the
// capability. The Dispatcher checks it for fixed routes; MCP checks it once the
// server name has selected the capability.
func (g *ExecutionGrant) Permits(capability api.CapabilityKind) bool {
	return slices.Contains(g.Capabilities, capability) && slices.Contains(g.Policy.Spec.AllowedCapabilities, capability)
}

// Clone freezes administrator-owned input before the transport retains it.
func (g *ExecutionGrant) Clone() *ExecutionGrant {
	if g == nil {
		return nil
	}
	out := *g
	out.Policy.Spec = *g.Policy.Spec.DeepCopy()
	out.Template.Spec = *g.Template.Spec.DeepCopy()
	out.Capabilities = slices.Clone(g.Capabilities)
	out.Allocations = maps.Clone(g.Allocations)
	return &out
}

// SameAuthority reports whether fresh grants exactly what g grants, so an open
// session may continue. It ignores the policy's maxActiveRuns, which bounds how
// many runs start but not what an admitted run may do, and the policy
// generation, which changes with any spec edit. Any other policy, template,
// capability, identity or allocation change revokes.
func (g *ExecutionGrant) SameAuthority(fresh *ExecutionGrant) bool {
	if g == nil || fresh == nil {
		return false
	}
	return equality.Semantic.DeepEqual(g.authority(), fresh.authority())
}

// authority is the grant without the fields that SameAuthority ignores.
func (g *ExecutionGrant) authority() *ExecutionGrant {
	out := g.Clone()
	out.Policy.Generation = 0
	out.Policy.Spec.MaxActiveRuns = nil
	return out
}

// BudgetLimits intersects current policy with the placement's issued ceiling.
// Exhaustion and missing managed allocations are explicit denials, rather than
// the zero values used for ordinary unbounded budgets; the error matches
// ErrRefusedBudget.
func (g *ExecutionGrant) BudgetLimits(cap api.CapabilityKind) (api.EndpointBudget, bool, error) {
	limits, configured := g.Policy.Spec.Budgets[cap]
	if !g.Managed {
		return limits, configured, nil
	}
	a, ok := g.Allocations[cap]
	if !ok || a.AccountKey == "" || !CeilingValid(cap, a.Ceiling) || a.Exhausted {
		return api.EndpointBudget{}, false, errAllocationDenied
	}
	limits.MaxUnits = tighter(limits.MaxUnits, a.Ceiling.MaxUnits)
	limits.MaxCostMicros = tighter(limits.MaxCostMicros, a.Ceiling.MaxCostMicros)
	return limits, true, nil
}

// CeilingValid reports a managed allocation's ceiling: positive units, or
// for model inference no unit limit (zero), and a cost cap that is positive
// or absent (ADR 0051).
func CeilingValid(cap api.CapabilityKind, c api.EndpointBudget) bool {
	return c.MaxCostMicros >= 0 && (c.MaxUnits > 0 || c.MaxUnits == 0 && cap == api.CapabilityModelInference)
}

func tighter(policy, allocation int64) int64 {
	if policy <= 0 {
		return allocation
	}
	if allocation <= 0 || policy < allocation {
		return policy
	}
	return allocation
}

// Meter selects the account and limits together for every capability
// entrypoint. Its error matches ErrRefusedBudget for an allocation the grant
// denies or a managed account the ledger confirms is absent, and
// ErrBudgetUnavailable when there is no tracker or a managed account cannot be
// read.
func (g *ExecutionGrant) Meter(ctx context.Context, tracker *budget.Tracker, cap api.CapabilityKind) (*budget.Meter, error) {
	limits, configured, err := g.BudgetLimits(cap)
	if err != nil || !configured {
		return nil, err
	}
	if tracker == nil {
		return nil, ErrBudgetUnavailable
	}
	if g.Managed {
		meter := tracker.InitializedMeter(g.Allocations[cap].AccountKey, limits)
		if _, err := meter.State(ctx); err != nil {
			return nil, ClassifyBudget(err)
		}
		return meter, nil
	}
	return tracker.Meter(budget.Account(g.Execution.UID, string(cap)), limits), nil
}
