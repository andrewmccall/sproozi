package docker_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"

	"github.com/andrewmccall/sproozi/internal/harness"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	budgetfile "github.com/andrewmccall/sproozi/internal/budget/file"
	"github.com/andrewmccall/sproozi/internal/gateway"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	runtimedocker "github.com/andrewmccall/sproozi/internal/runtime/docker"
	"github.com/andrewmccall/sproozi/internal/session"
)

const allocationID = "allocation-1"
const modelCapability = "model.inference"
const observedNativeUUID = "12345678-1234-1234-1234-123456789abc"
const selectedIgnoredFile = "needed.bin"

type observation struct {
	state    runtimedocker.Observation
	err      error
	blocked  chan struct{}
	observed chan struct{}
}

func (o *observation) Observe(ctx context.Context, _ runtimedocker.Instance) (runtimedocker.Observation, error) {
	if o.blocked != nil {
		close(o.observed)
		select {
		case <-o.blocked:
		case <-ctx.Done():
			return runtimedocker.Observation{}, ctx.Err()
		}
	}
	return o.state, o.err
}

type fixture struct {
	owner    *gatewaydocker.Owner
	ledger   *budgetfile.Ledger
	config   gatewaydocker.Config
	launch   session.Launch
	instance session.Incarnation
	observer *observation
}

func newOwner(t *testing.T) *fixture {
	t.Helper()
	dir := testutil.PrivateDir(t)
	ledger, err := budgetfile.NewLedger(filepath.Join(dir, "accounting"))
	if err != nil {
		t.Fatal(err)
	}
	instance := session.Incarnation{ExecutionID: allocationID, ResourceUID: strings.Repeat("a", 64)}
	observer := &observation{state: runtimedocker.Observation{Instance: runtimedocker.Instance{ID: instance.ResourceUID, Execution: instance.ExecutionID}, Running: true, Status: "running", PID: 42}}
	instructions := "trusted local instructions"
	config := gatewaydocker.Config{Directory: filepath.Join(dir, "grants"), Ledger: ledger, Observer: observer, Permissions: []harness.Permission{harness.PermissionAccount},
		Policy:   gateway.PolicySnapshot{Name: "local-policy", Spec: api.AgentPolicySpec{AllowedCapabilities: []api.CapabilityKind{api.CapabilityModelInference}, Budgets: map[api.CapabilityKind]api.EndpointBudget{api.CapabilityModelInference: {MaxUnits: 10, MaxCostMicros: 100}}}},
		Template: gateway.TemplateSnapshot{Name: "codex-mobile", Spec: api.AgentTemplateSpec{Instructions: instructions}}}
	owner, err := gatewaydocker.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{owner: owner, ledger: ledger, config: config, observer: observer, instance: instance,
		launch: session.Launch{Harness: harness.NativeCodex, ExecutionID: "session-1", OperationID: "move-1", AllocationID: allocationID, Epoch: 1, Placement: "local", ThreadID: observedNativeUUID, InstructionDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(instructions))), Deadline: time.Now().Add(time.Hour), CheckpointDigest: strings.Repeat("b", 64), Allowances: map[string]session.Allowance{modelCapability: {Units: session.Limit{Bounded: true, Value: 5}, CostMicros: session.Limit{Bounded: true, Value: 50}}}}}
	t.Cleanup(func() { _ = f.owner.Close(); _ = f.ledger.Close() })
	return f
}

func (f *fixture) initialized(t *testing.T) string {
	t.Helper()
	token, err := f.owner.Initialize(t.Context(), f.launch, f.instance)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestLocalOwnerActivationReservationRevocationAndReceipt(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if _, err := f.owner.Authenticate(t.Context(), token); err == nil {
		t.Fatal("inactive allocation authenticated")
	}
	if retry, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err != nil || retry != token {
		t.Fatalf("initialize retry changed token: equal=%v err=%v", retry == token, err)
	}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	grant, err := f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	if grant.Execution.Backend != gateway.BackendDocker || grant.Execution.UID != f.instance.ResourceUID {
		t.Fatal("grant did not bind actual Docker incarnation")
	}
	meter, err := grant.Meter(t.Context(), budget.NewTrackerWithLedger(f.ledger), api.CapabilityModelInference)
	if err != nil {
		t.Fatal(err)
	}
	r, err := meter.Reserve(t.Context(), 4, 40)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if _, err = f.owner.Authenticate(t.Context(), token); err == nil {
		t.Fatal("revoked token authenticated")
	}
	if err = f.owner.Revalidate(t.Context(), grant); !errors.Is(err, gateway.ErrGrantRevoked) {
		t.Fatalf("revoked grant remained valid: %v", err)
	}
	receipt, err := f.owner.Seal(t.Context(), f.launch, f.instance)
	if err != nil || receipt[modelCapability] != (budget.TrustedUsage{Units: 4, CostMicros: 40}) {
		t.Fatalf("conservative seal: %+v %v", receipt, err)
	}
	if err = r.Settle(2, 20); err != nil {
		t.Fatal(err)
	}
	retry, err := f.owner.Seal(t.Context(), f.launch, f.instance)
	if err != nil || retry[modelCapability] != receipt[modelCapability] {
		t.Fatalf("receipt changed after settlement: %+v %v", retry, err)
	}
	if err = f.owner.Activate(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("revoked execution reopened")
	}
	if _, err = meter.Reserve(t.Context(), 1, 1); err == nil {
		t.Fatal("sealed account admitted usage")
	}
}

func TestLocalOwnerRestartRetainsGrantAndAccounting(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	grant, err := f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	meter, err := grant.Meter(t.Context(), budget.NewTrackerWithLedger(f.ledger), api.CapabilityModelInference)
	if err != nil {
		t.Fatal(err)
	}
	if err = meter.Spend(t.Context(), 2, 20); err != nil {
		t.Fatal(err)
	}
	if err = f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	f.ledger, err = budgetfile.NewLedger(filepath.Dir(f.config.Directory) + "/accounting")
	if err != nil {
		t.Fatal(err)
	}
	f.config.Ledger = f.ledger
	f.owner, err = gatewaydocker.Open(f.config)
	if err != nil {
		t.Fatal(err)
	}
	grant, err = f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	meter, err = grant.Meter(t.Context(), budget.NewTrackerWithLedger(f.ledger), api.CapabilityModelInference)
	if err != nil {
		t.Fatal(err)
	}
	state, err := meter.State(t.Context())
	if err != nil || state.UnitsUsed != 2 || state.CostMicros != 20 {
		t.Fatalf("restart lost usage: %+v %v", state, err)
	}
}

func TestLocalOwnerDeniesChangedOrUnavailableExecution(t *testing.T) {
	for _, name := range []string{"wrong instance", "expired deadline", "exhausted allowance", "changed instructions", "observer unavailable", "stopped worker"} {
		t.Run(name, func(t *testing.T) {
			f := newOwner(t)
			switch name {
			case "wrong instance":
				f.observer.state.ID = strings.Repeat("c", 64)
			case "expired deadline":
				f.launch.Deadline = time.Now().Add(-time.Second)
			case "exhausted allowance":
				a := f.launch.Allowances[modelCapability]
				a.Units.Value = 0
				f.launch.Allowances[modelCapability] = a
			case "changed instructions":
				f.launch.InstructionDigest = strings.Repeat("c", 64)
			case "observer unavailable":
				f.observer.err = errors.New("engine unreachable")
			case "stopped worker":
				f.observer.state.Running = false
				f.observer.state.Status = "exited"
				f.observer.state.PID = 0
			}
			if _, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
				t.Fatal("invalid launch initialized")
			}
		})
	}
}

func TestLocalOwnerRecordLossCannotResetAnAllocation(t *testing.T) {
	for _, name := range []string{"registry", "ledger"} {
		t.Run(name, func(t *testing.T) {
			f := newOwner(t)
			token := f.initialized(t)
			if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
				t.Fatal(err)
			}
			grant, err := f.owner.Authenticate(t.Context(), token)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(f.config.Directory, allocationID+".json")
			if name == "ledger" {
				paths, err := filepath.Glob(filepath.Join(filepath.Dir(f.config.Directory), "accounting", "account-*.json"))
				if err != nil || len(paths) != 1 {
					t.Fatal("missing test ledger")
				}
				path = paths[0]
			}
			if err = os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if _, err = f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
				t.Fatal("lost allocation reset by initialization retry")
			}
			if name == "registry" {
				if _, err = f.owner.Authenticate(t.Context(), token); err == nil {
					t.Fatal("deleted registry authenticated")
				}
			} else if _, err = grant.Meter(t.Context(), budget.NewTrackerWithLedger(f.ledger), api.CapabilityModelInference); err == nil {
				t.Fatal("deleted ledger authorized")
			}
		})
	}
}

func TestLocalOwnerRejectsSecondWriterAndChangedRetry(t *testing.T) {
	f := newOwner(t)
	f.initialized(t)
	if owner, err := gatewaydocker.Open(f.config); err == nil {
		_ = owner.Close()
		t.Fatal("second owner opened registry")
	}
	changed := f.launch
	changed.OperationID = "different-operation"
	if _, err := f.owner.Initialize(t.Context(), changed, f.instance); err == nil {
		t.Fatal("changed retry replaced trusted intent")
	}
}

func TestLocalOwnerEmptyIgnoredSelectionRetriesAsNoSelection(t *testing.T) {
	f := newOwner(t)
	f.launch.IncludeIgnored = []string{}
	token := f.initialized(t)
	f.launch.IncludeIgnored = nil
	if retry, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err != nil || retry != token {
		t.Fatalf("empty selection retry: same token=%v err=%v", retry == token, err)
	}
	f.launch.IncludeIgnored = []string{}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	f.launch.IncludeIgnored = nil
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Seal(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
}

func TestInitialOwnerBindsNativeWithEquivalentEmptyIgnoredSelection(t *testing.T) {
	f := newOwner(t)
	f.launch.ThreadID, f.launch.CheckpointDigest = "", ""
	f.initialized(t)
	f.launch.IncludeIgnored = []string{}
	bound, err := f.owner.BindNative(t.Context(), f.launch, f.instance, observedNativeUUID)
	if err != nil || bound != observedNativeUUID {
		t.Fatalf("empty ignored native binding: %q %v", bound, err)
	}
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
}

// A first visit cancelled or stopped before it had a native conversation
// never binds a UUID; its usage must still seal, or it stays unfinalized
// forever. The receipt then refuses any late binding.
func TestInitialOwnerSealsWithoutNativeBinding(t *testing.T) {
	f := newOwner(t)
	f.launch.ThreadID, f.launch.CheckpointDigest = "", ""
	f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Seal(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("unbound first visit did not seal: %v", err)
	}
	if _, err := f.owner.BindNative(t.Context(), f.launch, f.instance, observedNativeUUID); err == nil {
		t.Fatal("native UUID bound after the receipt")
	}
}

func TestLocalOwnerIgnoredSelectionCannotChangeOnRetryOrNativeBinding(t *testing.T) {
	f := newOwner(t)
	f.launch.ThreadID, f.launch.CheckpointDigest = "", ""
	f.launch.IncludeIgnored = []string{selectedIgnoredFile}
	token := f.initialized(t)
	f.launch.IncludeIgnored[0] = "changed.bin"
	if _, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("initialization changed ignored selection")
	}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("activation changed ignored selection")
	}
	actual := observedNativeUUID
	if _, err := f.owner.BindNative(t.Context(), f.launch, f.instance, actual); err == nil {
		t.Fatal("native binding changed ignored selection")
	}
	f.launch.IncludeIgnored[0] = selectedIgnoredFile
	if retry, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err != nil || retry != token {
		t.Fatalf("original ignored selection lost: equal=%v err=%v", retry == token, err)
	}
	bound, err := f.owner.BindNative(t.Context(), f.launch, f.instance, actual)
	if err != nil || bound != actual {
		t.Fatalf("observed native binding with original ignored selection: %q %v", bound, err)
	}
}

func TestLocalOwnerRejectsInvalidIgnoredSelection(t *testing.T) {
	f := newOwner(t)
	f.launch.IncludeIgnored = []string{"../outside"}
	if _, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("unsafe ignored selection initialized")
	}
}

func TestInitialAllocationBindsOneObservedNativeUUID(t *testing.T) {
	f := newOwner(t)
	f.launch.ThreadID = ""
	f.launch.CheckpointDigest = ""
	original := f.launch
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), original, f.instance); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Authenticate(t.Context(), token); err != nil {
		t.Fatalf("initial real process could not make first request: %v", err)
	}
	actual := observedNativeUUID
	bound, err := f.owner.BindNative(t.Context(), original, f.instance, actual)
	if err != nil || bound != actual {
		t.Fatalf("bind: %q %v", bound, err)
	}
	retry, err := f.owner.BindNative(t.Context(), original, f.instance, actual)
	if err != nil || retry != actual {
		t.Fatalf("bind retry: %q %v", retry, err)
	}
	if _, err = f.owner.BindNative(t.Context(), original, f.instance, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"); err == nil {
		t.Fatal("native UUID rebound")
	}
	if err = f.owner.Revoke(t.Context(), original, f.instance); err != nil {
		t.Fatal(err)
	}
	if _, err = f.owner.Seal(t.Context(), original, f.instance); err != nil {
		t.Fatal(err)
	}
}

func TestBlockedEngineObservationCannotDelayRevocation(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	f.observer.blocked = make(chan struct{})
	f.observer.observed = make(chan struct{})
	authenticated := make(chan error, 1)
	go func() { _, err := f.owner.Authenticate(t.Context(), token); authenticated <- err }()
	<-f.observer.observed
	revoked := make(chan error, 1)
	go func() { revoked <- f.owner.Revoke(t.Context(), f.launch, f.instance) }()
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(f.observer.blocked)
		t.Fatal("engine observation held the authority fence")
	}
	close(f.observer.blocked)
	if err := <-authenticated; err == nil {
		t.Fatal("stale observation authenticated after revocation")
	}
}

// failingInitialization refuses to create accounts while fail is set, which
// leaves a grant initializing.
type failingInitialization struct {
	budget.Ledger
	fail bool
}

func (l *failingInitialization) Initialize(ctx context.Context, key budget.AccountKey) error {
	if l.fail {
		return errors.New("accounting unavailable")
	}
	return l.Ledger.Initialize(ctx, key)
}

// A grant revoked before all its accounts existed must still seal. Revoking
// from initializing first finishes creating the accounts, so every revoked
// grant can produce a receipt.
func TestRevokeFromInitializingKeepsSealPossible(t *testing.T) {
	f := newOwner(t)
	ledger := &failingInitialization{Ledger: f.ledger, fail: true}
	if err := f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.config.Ledger = ledger
	owner, err := gatewaydocker.Open(f.config)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = owner
	if _, err = f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("initialization succeeded without accounting")
	}
	// A revocation that cannot finish the accounts leaves the grant initializing.
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("revoked a grant whose accounts cannot exist")
	}
	ledger.fail = false
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	receipt, err := f.owner.Seal(t.Context(), f.launch, f.instance)
	if err != nil || receipt[modelCapability] != (budget.TrustedUsage{}) {
		t.Fatalf("revoked initializing grant cannot seal: %+v %v", receipt, err)
	}
	if _, err = f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("revoked grant initialized again")
	}
}

// A grant left initializing is revoked after its deadline, and still seals.
// Revoke finishes the accounts first, which is the work initialized does, so
// a deadline check on that step would leave the grant with no exit; the
// table test sees only revoke's own row.
func TestRevokeFromInitializingAfterDeadline(t *testing.T) {
	f := newOwner(t)
	ledger := &failingInitialization{Ledger: f.ledger, fail: true}
	if err := f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.config.Ledger = ledger
	owner, err := gatewaydocker.Open(f.config)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = owner
	if _, err = f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("initialization succeeded without accounting")
	}
	ledger.fail = false
	late := f.launch.Deadline.Add(time.Hour)
	gatewaydocker.SetClock(f.owner, func() time.Time { return late })
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("revoke of an initializing grant after the deadline: %v", err)
	}
	if _, err = f.owner.Seal(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("seal after the deadline: %v", err)
	}
}

// Revoking a grant that was never initialized reports it missing, so a
// cancelled preparation can tell it had nothing to revoke.
func TestRevokeMissingGrantReportsAbsence(t *testing.T) {
	f := newOwner(t)
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); !errors.Is(err, runtimedocker.ErrGrantMissing) {
		t.Fatalf("revoke of missing grant: %v", err)
	}
}

// Initializing or activating a grant that already holds the outcome replays
// it after the deadline; a new grant is refused (ADR 0058).
func TestGrantReplaysAfterDeadline(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	late := f.launch.Deadline.Add(time.Hour)
	gatewaydocker.SetClock(f.owner, func() time.Time { return late })
	if again, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err != nil || again != token {
		t.Fatalf("initialize replay after the deadline: %v", err)
	}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("activate replay after the deadline: %v", err)
	}
	if _, err := f.owner.Authenticate(t.Context(), token); err == nil {
		t.Fatal("grant authenticated after its deadline")
	}
	fresh := f.launch
	fresh.AllocationID = "allocation-2"
	instance := f.instance
	instance.ExecutionID = fresh.AllocationID
	if _, err := f.owner.Initialize(t.Context(), fresh, instance); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("new grant after its deadline: %v", err)
	}
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("revoke after the deadline: %v", err)
	}
	if _, err := f.owner.Seal(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("seal after the deadline: %v", err)
	}
}

// Save refuses a grant that load would refuse.
func TestGrantSaveValidates(t *testing.T) {
	f := newOwner(t)
	f.initialized(t)
	for name, change := range map[string]struct {
		phase   string
		receipt bool
	}{
		"unknown phase":         {phase: "paused"},
		"no phase":              {phase: ""},
		"receipt before revoke": {phase: "inactive", receipt: true},
	} {
		if err := gatewaydocker.SaveRetained(f.owner, allocationID, change.phase, change.receipt); err == nil {
			t.Errorf("%s: save accepted the record", name)
		}
	}
	// The same receipt is accepted on a revoked grant, so only the phase rule
	// refused it above.
	if err := gatewaydocker.SaveRetained(f.owner, allocationID, "revoked", true); err != nil {
		t.Fatalf("valid revoked record refused: %v", err)
	}
	if err := gatewaydocker.SaveRetained(f.owner, allocationID, "inactive", false); err != nil {
		t.Fatalf("valid record refused: %v", err)
	}
}

// A revoked grant whose receipt used more than its allowance, or whose
// receipt does not name exactly the allocated capabilities, is refused on
// save and so never retained; one that used exactly its bound is kept.
func TestGrantSaveRefusesAReceiptBeyondItsAllowance(t *testing.T) {
	f := newOwner(t)
	f.initialized(t)
	use := func(units, cost int64) map[string]budget.TrustedUsage {
		return map[string]budget.TrustedUsage{modelCapability: {Units: units, CostMicros: cost}}
	}
	for _, c := range []struct {
		name    string
		receipt map[string]budget.TrustedUsage
		ok      bool
	}{
		{"units at the bound", use(5, 0), true},
		{"cost at the bound", use(0, 50), true},
		{"units one over the bound", use(6, 0), false},
		{"cost one over the bound", use(0, 51), false},
		{"a capability the allowances do not have", map[string]budget.TrustedUsage{"github.pullRequest": {}}, false},
		{"a capability the receipt misses", map[string]budget.TrustedUsage{}, false},
	} {
		err := gatewaydocker.SaveRevoked(f.owner, allocationID, c.receipt)
		if c.ok != (err == nil) {
			t.Errorf("%s: save returned %v, want success %t", c.name, err, c.ok)
		}
	}
}

// An Activate replay of an active grant answers from the record and no longer
// re-observes the container, so it succeeds after the container stopped; the
// next Authenticate, which observes it on every request, refuses.
func TestGrantActivateReplayDoesNotReobserveAndAuthenticateRefuses(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	f.observer.state.Running, f.observer.state.Status, f.observer.state.PID = false, "exited", 0
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("activation replay: %v", err)
	}
	if _, err := f.owner.Authenticate(t.Context(), token); !errors.Is(err, gateway.ErrGrantRevoked) {
		t.Fatalf("authenticated a grant whose container stopped: %v", err)
	}
}

// Each operation is refused from the phases its table leaves out.
func TestGrantOperationsRefusedOutsideTheirPhases(t *testing.T) {
	f := newOwner(t)
	if _, err := f.owner.Seal(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("sealed a missing grant")
	}
	f.initialized(t)
	if _, err := f.owner.Seal(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("sealed an inactive grant")
	}
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("activated a revoked grant")
	}
	if _, err := f.owner.Initialize(t.Context(), f.launch, f.instance); err == nil {
		t.Fatal("initialized a revoked grant")
	}
	if err := f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatalf("revoke replay: %v", err)
	}
}
