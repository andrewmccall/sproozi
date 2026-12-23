package placement

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	fixtureLocal = "local"
)

// everyCapability is each kind of capability a session may be granted.
var everyCapability = []api.CapabilityKind{api.CapabilityModelInference, api.CapabilityKubernetesRead,
	api.CapabilityGitHubPullRequest, api.CapabilityNetworkEgress, api.CapabilityPackagesInstall, "mcp.deepwiki"}

// allowEvery gives a policy every capability, with the scopes admission needs
// and no budget.
func allowEvery(policy *api.AgentPolicy) {
	policy.Spec.AllowedCapabilities = everyCapability
	policy.Spec.MCPServers = map[string]api.MCPServerScope{"deepwiki": {Tools: map[string]api.MCPToolScope{"ask": {}}}}
	policy.Spec.PackagesInstall = api.PackagesInstallScope{Ecosystems: []api.PackageEcosystem{api.PackageEcosystemPyPI},
		MaxDownloadBytes: 1024, Artifacts: []api.PackageArtifact{{Name: "demo-tool", Version: "1.0.0",
			Filename: "demo_tool-1.0.0-py3-none-any.whl", SHA256: strings.Repeat("a", 64)}}}
}

// everyAllowance grants each capability a.
func everyAllowance(a session.Allowance) map[string]session.Allowance {
	out := make(map[string]session.Allowance, len(everyCapability))
	for _, capability := range everyCapability {
		out[string(capability)] = a
	}
	return out
}

// setupUnlimited is setup with an executor, opened from its configuration,
// that grants every capability with no limit, as its policy does. The launch
// asks for the same.
func setupUnlimited(t *testing.T) (*Placement, *admissionClient, *protocolExecutor, session.Launch, []byte) {
	t.Helper()
	p, kube, e, l, data := setup(t)
	config := p.config
	config.Allowances = everyAllowance(session.Allowance{})
	editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, allowEvery)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	unlimited, err := Open(config)
	if err != nil {
		t.Fatalf("an executor with no limits did not open: %v", err)
	}
	t.Cleanup(func() { _ = unlimited.Close() })
	unlimited.exec, unlimited.helperEndWait = p.exec, p.helperEndWait
	l.Allowances = everyAllowance(session.Allowance{})
	return unlimited, kube, e, l, data
}

// localPlacement stands for this machine's Docker placement: it runs any
// launch and charges each visit charge for every capability.
type localPlacement struct {
	checkpoint []byte
	digest     string
	charge     budget.TrustedUsage
	launches   []session.Launch
	visits     map[string]session.Observation
}

func (p *localPlacement) Prepare(_ context.Context, l session.Launch, _ []byte) (session.Incarnation, error) {
	i := session.Incarnation{ExecutionID: l.AllocationID, ResourceUID: uuid.NewString()}
	p.launches = append(p.launches, l)
	p.visits[l.AllocationID] = session.Observation{Launch: l, Incarnation: i, State: session.PlacementPrepared}
	return i, nil
}

func (p *localPlacement) Activate(_ context.Context, l session.Launch, i session.Incarnation) error {
	p.visits[l.AllocationID] = session.Observation{Launch: l, Incarnation: i, State: session.PlacementActive}
	return nil
}

func (p *localPlacement) Stop(_ context.Context, l session.Launch, i session.Incarnation) (session.Stopped, error) {
	usage := make(map[string]budget.TrustedUsage, len(l.Allowances))
	for name := range l.Allowances {
		usage[name] = p.charge
	}
	return session.Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: l.ThreadID,
		Checkpoint: p.checkpoint, CheckpointDigest: p.digest,
		Receipt: &session.Receipt{Launch: l, Incarnation: i, Usage: usage}}, nil
}

func (p *localPlacement) Inspect(_ context.Context, l session.Launch) (session.Observation, error) {
	if visit, ok := p.visits[l.AllocationID]; ok {
		return visit, nil
	}
	return session.Observation{Launch: l, State: session.PlacementAbsent}, nil
}

func (p *localPlacement) Abort(context.Context, session.Launch, session.Incarnation) (session.Observation, error) {
	return session.Observation{}, errors.New("not used")
}

// startLocal starts l's execution at home, whose coordinator reaches p over
// the placement protocol.
func startLocal(t *testing.T, p *Placement, l session.Launch, data []byte, charge budget.TrustedUsage) (*session.Coordinator, *localPlacement) {
	t.Helper()
	return startLocalThrough(t, p, l, data, charge, func(c *profile.Client) session.Placement { return c })
}

// startLocalThrough is startLocal whose home reaches p through what through
// makes of its client.
func startLocalThrough(t *testing.T, p *Placement, l session.Launch, data []byte, charge budget.TrustedUsage,
	through func(*profile.Client) session.Placement,
) (*session.Coordinator, *localPlacement) {
	t.Helper()
	executor := l
	executor.Allowances = p.config.Allowances
	_, remote, _ := remoteHome(t, p, executor)
	local := &localPlacement{checkpoint: data, digest: l.CheckpointDigest, charge: charge, visits: map[string]session.Observation{}}
	home, err := session.Open(filepath.Join(testutil.PrivateDir(t), "home"),
		map[string]session.Placement{fixtureLocal: local, l.Placement: through(remote)}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = home.Close() })
	l.Placement, l.Epoch = fixtureLocal, 1
	if _, err = home.Create(l, data, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := home.Recover(t.Context(), l.ExecutionID); err != nil || r.Phase != session.PhaseActive {
		t.Fatalf("local visit: %s %v", r.Phase, err)
	}
	return home, local
}

// useUnlimited charges usage to every account of a cluster visit, as the
// gateway does for a visit with no limit.
func useUnlimited(t *testing.T, p *Placement, i session.Incarnation, usage budget.TrustedUsage) {
	t.Helper()
	for _, capability := range everyCapability {
		meter := budget.NewTrackerWithLedger(p.ledger).InitializedMeter(budget.Account(i.ExecutionID, string(capability)), api.EndpointBudget{})
		held, done, err := meter.ReserveRequest(t.Context(), 1, 1, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = held.Settle(usage.Units, usage.CostMicros)
		done()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// wantUsage checks that a visit's sealed receipt has used for every
// capability.
func wantUsage(t *testing.T, visit session.Visit, used budget.TrustedUsage) {
	t.Helper()
	for _, capability := range everyCapability {
		if got, ok := visit.Receipt.Usage[string(capability)]; !ok || got != used {
			t.Fatalf("%s finalized %+v, want %+v", capability, got, used)
		}
	}
}

func wantDenied(t *testing.T, err error, what string) {
	t.Helper()
	var rejection *profile.Rejection
	if !errors.As(err, &rejection) || rejection.Code != profile.CodeDenied {
		t.Fatalf("%s: err = %v, want denied", what, err)
	}
}

// A session with no limit for any capability moves to an executor that has
// none and back. It has no limit at any visit, and each visit's usage is
// counted and sealed (ADR 0051).
func TestUnlimitedSessionMovesToTheClusterAndBack(t *testing.T) {
	t.Parallel()
	p, _, _, l, data := setupUnlimited(t)
	home, local := startLocal(t, p, l, data, budget.TrustedUsage{Units: 1_000_000, CostMicros: 3})

	r, err := home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
	if err != nil || r.Phase != session.PhaseActive || r.Active.Launch.Placement != p.config.Name {
		t.Fatalf("move to the cluster: %+v %v", r, err)
	}
	used := budget.TrustedUsage{Units: 5_000_000, CostMicros: 7}
	useUnlimited(t, p, r.Active.Incarnation, used)

	r, err = home.Move(t.Context(), l.ExecutionID, uuid.NewString(), fixtureLocal)
	if err != nil || r.Phase != session.PhaseActive || len(r.Visits) != 2 || len(local.launches) != 2 {
		t.Fatalf("move back: %+v %v", r, err)
	}
	unlimited := everyAllowance(session.Allowance{})
	for _, allowances := range []session.Allowances{r.Visits[0].Launch.Allowances, r.Visits[1].Launch.Allowances,
		r.Active.Launch.Allowances, r.Remaining} {
		if !maps.Equal(allowances, unlimited) {
			t.Fatalf("the session got a limit: %+v", allowances)
		}
	}
	wantUsage(t, r.Visits[0], local.charge)
	wantUsage(t, r.Visits[1], used)
}

// A task and an interactive session the executor starts itself run with no
// limits, when it has none, and finish with their usage sealed.
func TestExecutorWithoutLimitsRunsItsOwnWork(t *testing.T) {
	t.Parallel()
	for name, task := range map[string]string{"task": "Fix the fixture", "interactive session": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _, e, l, data := setupUnlimited(t)
			l = freshLaunch(t, e, l, data, task)
			l.Epoch = 1
			owner, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"), map[string]session.Placement{l.Placement: p}, fixtureMax)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = owner.Close() })
			if _, err = owner.Create(l, e.initial, ""); err != nil {
				t.Fatal(err)
			}
			r, err := owner.Recover(t.Context(), l.ExecutionID)
			if err != nil || r.Phase != session.PhaseActive {
				t.Fatalf("start: %s %v", r.Phase, err)
			}
			used := budget.TrustedUsage{Units: 9_000_000, CostMicros: 2}
			useUnlimited(t, p, r.Active.Incarnation, used)
			r, err = owner.Finalize(t.Context(), l.ExecutionID, uuid.NewString())
			if err != nil || len(r.Visits) != 1 {
				t.Fatalf("stop: %+v %v", r, err)
			}
			wantUsage(t, r.Visits[0], used)
		})
	}
}

// An executor with no limits admits a session with none, until the executor
// or the policy sets a limit on any one capability. Then it denies the
// session, creating nothing, rather than giving it that limit.
func TestALimitDeniesASessionWithoutOne(t *testing.T) {
	t.Parallel()
	for _, capability := range everyCapability {
		limit := func(units, cost int64) func(*testing.T, *Placement, client.Client) {
			return func(t *testing.T, _ *Placement, kube client.Client) {
				editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, func(policy *api.AgentPolicy) {
					policy.Spec.Budgets = map[api.CapabilityKind]api.EndpointBudget{capability: {MaxUnits: units, MaxCostMicros: cost}}
				})
			}
		}
		for name, set := range map[string]func(*testing.T, *Placement, client.Client){
			"executor units": func(_ *testing.T, p *Placement, _ client.Client) {
				p.config.Allowances[string(capability)] = session.Allowance{Units: session.Limit{Bounded: true, Value: 1 << 40}}
			},
			"executor lacks it":     func(_ *testing.T, p *Placement, _ client.Client) { delete(p.config.Allowances, string(capability)) },
			"policy units":          limit(1<<40, 0),
			"policy cost":           limit(0, 1<<40),
			"policy negative units": limit(-1, 0),
			"policy lacks it": func(t *testing.T, _ *Placement, kube client.Client) {
				editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, func(policy *api.AgentPolicy) {
					policy.Spec.AllowedCapabilities = slices.DeleteFunc(slices.Clone(everyCapability),
						func(c api.CapabilityKind) bool { return c == capability })
				})
			},
		} {
			t.Run(string(capability)+" "+name, func(t *testing.T) {
				t.Parallel()
				p, kube, _, l, data := setupUnlimited(t)
				if _, err := p.liveProfileInput(t.Context(), l, false); err != nil {
					t.Fatalf("a session with no limits was refused before any was set: %v", err)
				}
				set(t, p, kube)
				_, err := p.Prepare(t.Context(), l, data)
				wantDenied(t, err, "a session with no limit under one")
				if kube.runCreates != 0 {
					t.Fatal("the denied session created a run")
				}
			})
		}
	}
}

// An allowance used up is never no limit, for any capability: an executor
// without one denies it, and it does not match a registration without one.
func TestAnExhaustedAllowanceIsNotUnlimitedOnTheCluster(t *testing.T) {
	t.Parallel()
	spent := session.Limit{Bounded: true, Value: 0}
	for _, capability := range everyCapability {
		for name, a := range map[string]session.Allowance{
			"units": {Units: spent}, "cost": {CostMicros: spent}, "both": {Units: spent, CostMicros: spent},
		} {
			t.Run(string(capability)+" "+name, func(t *testing.T) {
				t.Parallel()
				p, kube, _, l, data := setupUnlimited(t)
				l.Allowances[string(capability)] = a
				_, err := p.Prepare(t.Context(), l, data)
				wantDenied(t, err, "an exhausted allowance")
				var records corev1.ConfigMapList
				if err := kube.List(t.Context(), &records); err != nil || len(records.Items) != 0 || kube.runCreates != 0 {
					t.Fatalf("an exhausted allowance was registered: %d records, %d runs, %v", len(records.Items), kube.runCreates, err)
				}
				unlimited := map[api.CapabilityKind]api.EndpointBudget{}
				for _, c := range everyCapability {
					unlimited[c] = api.EndpointBudget{}
				}
				if ceilingsMatch(l, unlimited) {
					t.Fatal("an exhausted allowance matched a registration without a limit")
				}
				l.Allowances[string(capability)] = session.Allowance{}
				if !ceilingsMatch(l, unlimited) {
					t.Fatal("an allowance without a limit did not match its registration")
				}
				delete(unlimited, capability)
				unlimited["mcp.other"] = api.EndpointBudget{}
				if ceilingsMatch(l, unlimited) {
					t.Fatal("a capability absent from the registration matched as no limit")
				}
			})
		}
	}
}

// A session that used up one capability's limit at home does not start on an
// executor without limits: the move ends with that limit still spent.
func TestASpentSessionDoesNotMoveToAnUnlimitedExecutor(t *testing.T) {
	t.Parallel()
	for _, capability := range everyCapability {
		t.Run(string(capability), func(t *testing.T) {
			t.Parallel()
			p, kube, _, l, data := setupUnlimited(t)
			l.Allowances[string(capability)] = session.Allowance{Units: session.Limit{Bounded: true, Value: 5}}
			home, _ := startLocal(t, p, l, data, budget.TrustedUsage{Units: 5})
			r, err := home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
			if !errors.Is(err, session.ErrStartRefused) || r.Active != nil || kube.runCreates != 0 {
				t.Fatalf("move of a spent session: %+v, %d runs, %v", r, kube.runCreates, err)
			}
			if got := r.Remaining[string(capability)].Units; !got.Exhausted() {
				t.Fatalf("remaining units %+v, want bounded at 0", got)
			}
		})
	}
}

// A visit's retained record whose allowance lost a limit is refused, not read
// as a visit with none, so nothing it would authorise can run.
func TestARetainedVisitMissingALimitIsRefused(t *testing.T) {
	t.Parallel()
	p, _, _, l, data := setupUnlimited(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	const whole = `"kubernetes.read":{"units":{"bounded":false,"value":0},"costMicros":{"bounded":false,"value":0}}`
	files, err := filepath.Glob(filepath.Join(p.config.Directory, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	changed := 0
	for _, file := range files {
		record, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		cut := strings.ReplaceAll(string(record), whole, `"kubernetes.read":{"costMicros":{"bounded":false,"value":0}}`)
		if cut == string(record) {
			continue
		}
		changed++
		if err = os.WriteFile(file, []byte(cut), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if changed == 0 {
		t.Fatalf("no retained record among %v states the allowance", files)
	}
	if err = p.Activate(t.Context(), l, i); err == nil {
		t.Fatal("a retained visit without a unit limit activated")
	}
}
