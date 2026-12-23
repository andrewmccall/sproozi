// Package placement owns one administrator-configured Kubernetes session profile.
package placement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andrewmccall/sproozi/internal/agentcontract"
	"github.com/andrewmccall/sproozi/internal/deadline"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	budgetkube "github.com/andrewmccall/sproozi/internal/budget/kubernetes"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	policyengine "github.com/andrewmccall/sproozi/internal/policy/kubernetes"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	runtimekube "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const fixedTask = "Continue the admitted native session"
const nativeContainer = sandboxpod.AgentContainer
const helperPath = "/usr/local/bin/checkpoint"
const nativePath = "/usr/local/bin/native-session"
const helperCapture = "capture-stopped"
const helperCaptureInterrupted = "capture-interrupted"
const helperCaptureFiles = "capture-files"

// helperCheck says whether helperCapture could save a visit that still runs.
const helperCheck = "check-stopped"
const helperFinish = "finish"
const helperPrepare = "prepare"
const helperPrepareWorkspace = "prepare-workspace"

// DefaultBudgetNamespace is where the installed gateway keeps its BudgetLedger
// resources (ADR 0045). The executor initializes and seals the accounts the
// gateway charges, so both must name the same namespace.
const DefaultBudgetNamespace = "sproozi-system"

// Config is administrator-owned; requests cannot override templates, namespace,
// credentials, commands or limits. Directory must be private durable storage.
type Config struct {
	Harness                                                             harness.NativeKind
	Kube                                                                client.Client
	RESTConfig                                                          *rest.Config
	Namespace, AgentNamespace, TemplateName, Principal, Directory, Name string
	// BudgetNamespace holds the run accounts the gateway charges. It must be
	// the gateway's BUDGET_NAMESPACE; empty means DefaultBudgetNamespace.
	BudgetNamespace    string
	InstructionDigest  string
	Allowances         map[string]session.Allowance
	MaxDuration        time.Duration
	MaxCheckpointBytes int64
	// Log, when set, receives a line for each stop that discards what its
	// visit's harness did (ADR 0083).
	Log io.Writer
}

// logf writes one line to the configured log.
func (p *Placement) logf(format string, args ...any) {
	if p.config.Log != nil {
		_, _ = fmt.Fprintf(p.config.Log, format+"\n", args...)
	}
}

type Placement struct {
	config   Config
	registry *registry.Store
	ledger   budget.Ledger
	exec     commandExecutor
	mu       sync.RWMutex
	journals session.JournalLocks
	// contradictions holds each contradicted retained record already logged.
	contradictions sync.Map
	lock           *os.File
	// abortWait bounds one AbortPreparation (abortPreparationWait).
	abortWait time.Duration
	// fenceWait bounds a cancellation's wait for its Pod's agent container
	// to be seen to stop (fenceCancelledWait).
	fenceWait time.Duration
	// helperEndWait bounds a stop's wait, after its finish failed, for the
	// Pod to show the checkpoint helper ended (helperEndWait).
	helperEndWait time.Duration
	// startRound is how long one Prepare waits for its Pod (startRound).
	startRound time.Duration
}

// Open holds one filesystem owner lock for the configured profile. Kubernetes
// CAS records independently retain exact remote identity and immutable receipts.
func Open(config Config) (*Placement, error) {
	if config.BudgetNamespace == "" {
		config.BudgetNamespace = DefaultBudgetNamespace
	}
	if config.AgentNamespace == "" {
		config.AgentNamespace = runtimekube.AgentsNamespace
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	config.Allowances = maps.Clone(config.Allowances)
	if err := os.MkdirAll(config.Directory, 0700); err != nil {
		return nil, err
	}
	if err := privatePath(config.Directory, true); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(config.Directory, "owner.lock"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = privatePath(lock.Name(), false); err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, errors.New("placement: profile already owned")
	}
	store, err := registry.NewStore(config.Kube, config.Namespace)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	executor, err := newExecutor(config.RESTConfig)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return &Placement{config: config, registry: store, ledger: budgetkube.NewLedger(config.Kube, config.BudgetNamespace), exec: executor, lock: lock, abortWait: abortPreparationWait,
		fenceWait: fenceCancelledWait, helperEndWait: helperEndWait, startRound: startRound}, nil
}
func validateConfig(config Config) error {
	if config.Harness.Validate() != nil || config.Kube == nil || config.RESTConfig == nil || len(validation.IsDNS1123Label(config.Namespace)) != 0 || len(validation.IsDNS1123Label(config.BudgetNamespace)) != 0 || config.AgentNamespace != runtimekube.AgentsNamespace || len(validation.IsDNS1123Subdomain(config.TemplateName)) != 0 || config.Principal == "" || config.Name == "" || !digestValid(config.InstructionDigest) || config.MaxDuration < 0 || config.MaxCheckpointBytes <= 0 || config.MaxCheckpointBytes > 256<<20 || !filepath.IsAbs(config.Directory) || len(config.Allowances) == 0 || len(config.Allowances) > 32 {
		return errors.New("placement: invalid fixed configuration")
	}
	for _, allowance := range config.Allowances {
		if !allowance.Valid() {
			return errors.New("placement: each unit and cost limit must be positive or none")
		}
	}
	return nil
}

func (p *Placement) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lock == nil {
		return nil
	}
	// A process that starts meanwhile can share the lock until it runs.
	err := privatefs.UnlockClose(p.lock)
	p.lock = nil
	return err
}

func (p *Placement) lockOperation(l session.Launch) (func(), error) {
	if l.Harness != p.config.Harness || !idValid(l.ExecutionID) || !idValid(l.AllocationID) {
		return nil, &profile.Rejection{Code: profile.CodeInvalid}
	}
	p.mu.RLock()
	// The epoch replay record is shared by allocations in one logical session;
	// allocation files must also remain exclusive under conflicting session IDs.
	unlockSession := p.journals.Lock("session/" + l.ExecutionID)
	unlockAllocation := p.journals.Lock("allocation/" + l.AllocationID)
	unlock := func() { unlockAllocation(); unlockSession(); p.mu.RUnlock() }
	if p.lock == nil {
		unlock()
		return nil, errors.New("placement: closed")
	}
	return unlock, nil
}

// tryLockOperation is lockOperation that reports busy instead of waiting
// while another operation holds the launch's session or allocation.
func (p *Placement) tryLockOperation(l session.Launch) (unlock func(), busy bool, err error) {
	if l.Harness != p.config.Harness || !idValid(l.ExecutionID) || !idValid(l.AllocationID) {
		return nil, false, &profile.Rejection{Code: profile.CodeInvalid}
	}
	p.mu.RLock()
	unlockSession, ok := p.journals.TryLock("session/" + l.ExecutionID)
	if !ok {
		p.mu.RUnlock()
		return nil, true, nil
	}
	unlockAllocation, ok := p.journals.TryLock("allocation/" + l.AllocationID)
	if !ok {
		unlockSession()
		p.mu.RUnlock()
		return nil, true, nil
	}
	unlock = func() { unlockAllocation(); unlockSession(); p.mu.RUnlock() }
	if p.lock == nil {
		unlock()
		return nil, false, errors.New("placement: closed")
	}
	return unlock, false, nil
}

func digestValid(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
}
func idValid(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil && u.String() == s
}
func runName(l session.Launch) string {
	sum := sha256.Sum256([]byte(l.AllocationID))
	return "session-" + hex.EncodeToString(sum[:])[:40]
}
func inc(r registry.Record) session.Incarnation {
	return session.Incarnation{ExecutionID: r.RunUID, ResourceUID: r.PodUID}
}
func account(r registry.Record, name api.CapabilityKind) budget.AccountKey {
	return budget.AccountKey(budget.Account(r.RunUID, string(name)))
}

// liveProfileInput checks l against the live template and policy: the caller,
// its instructions, capabilities, allowances and deadline. It does not apply
// the runtime rules, which gate only the building of a Pod (ADR 0077):
// Activate and Attach act on a session whose Pod exists, so a runtime edited
// since does not deny or cut it.
func (p *Placement) liveProfileInput(ctx context.Context, l session.Launch, initial bool) (map[api.CapabilityKind]api.EndpointBudget, error) {
	ceilings, _, err := p.checkLaunch(ctx, l, initial)
	return ceilings, err
}

// prepareProfile is liveProfileInput for Prepare. A launch that has no
// registration yet would have its Pod built from the runtime, so one whose
// runtime cannot launch a sandbox is refused with the reason a run's admission
// would give (ADR 0067): until an administrator fixes the runtime it can never
// start, so its start ends. A repeated Prepare of a registered launch is not
// refused for the runtime: the controller checks it if the Pod is still to be
// built, and the wait reports that run's end.
func (p *Placement) prepareProfile(ctx context.Context, l session.Launch, initial bool) (map[api.CapabilityKind]api.EndpointBudget, error) {
	ceilings, runtimeInvalid, err := p.checkLaunch(ctx, l, initial)
	if err != nil || runtimeInvalid == "" {
		return ceilings, err
	}
	if local, loadErr := p.load(l); loadErr == nil && local.Reference.UID != "" {
		return ceilings, nil
	}
	return nil, refuse("%s", runtimeInvalid)
}

// checkLaunch makes liveProfileInput's checks and, beside them, says in
// runtimeInvalid why the runtime cannot launch a sandbox, if it cannot. That
// is returned only when every other check has passed, so a caller the
// template, policy or deadline cap denies gets the bare denial and learns
// nothing about the runtime. A usage limit is the one cause a denial states,
// by the capabilities it limits: see ceilings.
func (p *Placement) checkLaunch(ctx context.Context, l session.Launch, initial bool) (
	ceilings map[api.CapabilityKind]api.EndpointBudget, runtimeInvalid string, err error,
) {
	if err := p.validateInput(l, initial); err != nil {
		return nil, "", err
	}
	if deadline.At(l.Deadline).Passed(time.Now()) {
		return nil, "", &profile.Rejection{Code: profile.CodeExpired}
	}
	var template api.AgentTemplate
	var policy api.AgentPolicy
	var runtime api.AgentRuntime
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: p.config.TemplateName}, &template); err != nil {
		return nil, "", err
	}
	if template.Annotations[registry.ManagedTemplateAnnotation] != "true" || registry.InstructionsDigest(template.Spec.Instructions) != l.InstructionDigest {
		return nil, "", &profile.Rejection{Code: profile.CodeDenied}
	}
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: template.Spec.PolicyRef.Name}, &policy); err != nil {
		return nil, "", err
	}
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: template.Spec.RuntimeRef.Name}, &runtime); err != nil {
		return nil, "", err
	}
	if err := runtimekube.ValidateManagedTemplate(&runtime, p.config.Harness); err != nil {
		// Reported last: see checkLaunch.
		runtimeInvalid = runtimekube.RuntimeInvalidMessage(&runtime, err)
	}
	capabilities := make([]api.CapabilityKind, 0, len(l.Allowances))
	for name := range l.Allowances {
		capabilities = append(capabilities, api.CapabilityKind(name))
	}
	if policyengine.Evaluate(policy.Spec, template.Spec, api.AgentRunSpec{Capabilities: capabilities}, runtime.Spec) != nil {
		return nil, "", &profile.Rejection{Code: profile.CodeDenied}
	}
	// The executor's maxDuration and the policy's maxExecutionDuration each
	// cap the deadline when set; under either cap a launch must have one.
	// With neither, any deadline is admitted, none included (ADR 0056).
	duration := p.config.MaxDuration
	if limit := policy.Spec.MaxExecutionDuration.Duration; limit > 0 && (duration == 0 || limit < duration) {
		duration = limit
	}
	if !deadline.At(l.Deadline).Fits(time.Now(), duration) {
		return nil, "", &profile.Rejection{Code: profile.CodeDenied}
	}
	if ceilings, err = p.ceilings(l, policy.Spec); err != nil {
		return nil, "", err
	}
	return ceilings, runtimeInvalid, nil
}

// ceilings is what each capability of l may use, for its registration. It
// refuses an exhausted allowance and one larger than the executor or the
// policy allows, which an allowance with no limit is under any limit, and
// then names the capabilities they limit (ADR 0104); it never lowers one. A
// ceiling of zero is therefore always no limit (ADR 0051).
func (p *Placement) ceilings(l session.Launch, policy api.AgentPolicySpec) (map[api.CapabilityKind]api.EndpointBudget, error) {
	executor := func(name string) (session.Allowance, bool) {
		limit, granted := p.config.Allowances[name]
		return limit, granted
	}
	live := func(name string) (session.Allowance, bool) {
		limit := registry.Allowance(policy.Budgets[api.CapabilityKind(name)])
		return limit, limit.Valid() && slices.Contains(policy.AllowedCapabilities, api.CapabilityKind(name))
	}
	if err := profile.CheckLimits(l.Allowances, executor, live); err != nil {
		return nil, err
	}
	ceilings := make(map[api.CapabilityKind]api.EndpointBudget, len(l.Allowances))
	for name, a := range l.Allowances {
		ceiling, valid := a.Ceiling()
		if !valid {
			return nil, &profile.Rejection{Code: profile.CodeDenied}
		}
		ceilings[api.CapabilityKind(name)] = ceiling
	}
	return ceilings, nil
}

// StoreProfile retains a profile archive that a later launch names by digest.
func (p *Placement) StoreProfile(ctx context.Context, digest string, archive []byte) error {
	return registry.StoreProfile(ctx, p.config.Kube, p.config.Namespace, digest, archive)
}

// requireProfile refuses a launch naming a profile this executor never stored,
// before any registration or run exists.
func (p *Placement) requireProfile(ctx context.Context, l session.Launch) error {
	if l.ProfileDigest == "" {
		return nil
	}
	_, err := registry.ReadProfile(ctx, p.config.Kube, p.config.Namespace, l.ProfileDigest)
	if apierrors.IsNotFound(err) || errors.Is(err, registry.ErrConflict) {
		return &profile.Rejection{Code: profile.CodeInvalid}
	}
	return err
}

func (p *Placement) registration(l session.Launch, ceilings map[api.CapabilityKind]api.EndpointBudget) registry.Registration {
	return registry.Registration{Harness: p.config.Harness, Principal: p.config.Principal, SessionID: l.ExecutionID, Epoch: l.Epoch, OperationID: l.OperationID, NativeUUID: l.ThreadID, InstructionDigest: l.InstructionDigest, OriginalDeadline: l.Deadline.UTC(), TemplateName: p.config.TemplateName, Ceilings: ceilings, Task: l.Task, CheckpointDigest: l.CheckpointDigest, IncludeIgnored: append([]string(nil), l.IncludeIgnored...), IntendedRunName: runName(l), ProfileDigest: l.ProfileDigest, Login: l.Login}
}

// Prepare restores the launch's input inertly: the checkpoint it names, or,
// for a first visit with no thread and no checkpoint, a captured Git workspace
// in a fresh native home. The client supplies no native UUID for a first
// visit; the trusted placement binds the genuine one once it observes it.
func (p *Placement) Prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Incarnation{}, err
	}
	defer unlock()
	if local, err := p.load(l); err == nil && local.PreparationAborted {
		// An aborted preparation never starts. Its own launch is refused,
		// so a coordinator whose end of it was unproven replays the abort
		// (ADR 0067). load answers conflict for any other launch of the
		// allocation.
		return session.Incarnation{}, p.abortedRefusal(ctx, local)
	}
	if l.ThreadID == "" && l.CheckpointDigest == "" {
		return p.prepareWorkspace(ctx, l, data)
	}
	ceilings, err := p.prepareProfile(ctx, l, false)
	if err != nil {
		return session.Incarnation{}, err
	}
	meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
	if err != nil || meta.Harness != l.Harness || meta.ThreadID != l.ThreadID || meta.SHA256 != l.CheckpointDigest {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeInvalid}
	}
	if err = checkpoint.ValidateContinuity(data, l.Harness, l.InstructionDigest, p.config.MaxCheckpointBytes); err != nil {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeInvalid}
	}
	if err = p.requireProfile(ctx, l); err != nil {
		return session.Incarnation{}, err
	}
	local, err := p.persistIntent(l, data)
	if err != nil {
		return session.Incarnation{}, err
	}
	record, err := p.registry.Create(ctx, p.registration(l, ceilings))
	if err != nil {
		return session.Incarnation{}, semantic(err)
	}
	if local, err = p.adopt(local, record); err != nil {
		return session.Incarnation{}, err
	}
	return p.prepare(ctx, local, record)
}

// prepareWorkspace restores a captured Git workspace into a fresh native home.
// The caller holds the operation lock.
func (p *Placement) prepareWorkspace(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	if len(data) == 0 || int64(len(data)) > p.config.MaxCheckpointBytes {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeInvalid}
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	// A lost prepare acknowledgement observes the original exact incarnation,
	// even after its bounded execution stopped or expired. This grants no activation.
	existing, loadErr := p.load(l)
	if loadErr == nil && existing.WorkspaceDigest != "" {
		if existing.WorkspaceDigest != digest {
			return session.Incarnation{}, &profile.Rejection{Code: profile.CodeConflict}
		}
		if existing.Reference.UID != "" {
			_, r, err := p.retained(ctx, l)
			if err != nil {
				return session.Incarnation{}, semantic(err)
			}
			if r.Phase == registry.Prepared {
				return p.prepared(ctx, r)
			}
			if r.Phase == registry.Active || r.Phase == registry.Stopped {
				return inc(r), nil
			}
		}
	} else if loadErr != nil && !os.IsNotExist(loadErr) {
		return session.Incarnation{}, loadErr
	}
	ceilings, err := p.prepareProfile(ctx, l, true)
	if err != nil {
		return session.Incarnation{}, err
	}
	local, err := p.persistIntent(l, data)
	if err != nil {
		return session.Incarnation{}, err
	}
	retainedInput, err := p.readArtifact(l.AllocationID, "input")
	if err != nil {
		return session.Incarnation{}, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(retainedInput)) != digest {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if local.WorkspaceDigest == "" {
		if local.Reference.UID != "" || local.OutputDigest != "" {
			return session.Incarnation{}, &profile.Rejection{Code: profile.CodeConflict}
		}
		local.WorkspaceDigest = digest
		if err = p.save(local, nil); err != nil {
			return session.Incarnation{}, err
		}
	} else if local.WorkspaceDigest != digest {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if err = p.requireProfile(ctx, l); err != nil {
		return session.Incarnation{}, err
	}
	registration := p.registration(l, ceilings)
	registration.WorkspaceDigest = digest
	r, err := p.registry.Create(ctx, registration)
	if err != nil {
		return session.Incarnation{}, semantic(err)
	}
	if local, err = p.adopt(local, r); err != nil {
		return session.Incarnation{}, err
	}
	return p.prepare(ctx, local, r)
}

// prepared answers a repeated Prepare of a visit that was prepared, which is
// refused once its Pod can no longer run it.
func (p *Placement) prepared(ctx context.Context, r registry.Record) (session.Incarnation, error) {
	if _, err := p.runningPod(ctx, r); err != nil {
		return session.Incarnation{}, err
	}
	return inc(r), nil
}

func (p *Placement) prepare(ctx context.Context, local retained, r registry.Record) (session.Incarnation, error) {
	if r.Phase == registry.Prepared {
		return p.prepared(ctx, r)
	}
	if r.Phase == registry.Active {
		return inc(r), nil
	}
	if r.Phase == registry.Cancelled {
		return session.Incarnation{}, neverStarts(r)
	}
	if r.Phase != registry.Creating && r.Phase != registry.Bound {
		return session.Incarnation{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if r.RunUID != "" {
		// A registration that bound a run never gets another: a run that
		// ended, was deleted or was replaced refuses the start (ADR 0067).
		if refused := p.startRefused(ctx, r); refused != nil {
			return session.Incarnation{}, refused
		}
	}
	run, err := p.ensureRun(ctx, r)
	if err != nil {
		return session.Incarnation{}, err
	}
	r, err = p.registry.BindRun(ctx, r.Reference, string(run.UID))
	if err != nil {
		return session.Incarnation{}, semantic(err)
	}
	pod, err := p.waitPod(ctx, r, true)
	if err != nil {
		return session.Incarnation{}, err
	}
	r, err = p.registry.BindPod(ctx, r.Reference, string(pod.UID))
	if err != nil {
		return session.Incarnation{}, semantic(err)
	}
	data, err := p.readArtifact(local.Launch.AllocationID, "input")
	if err != nil {
		return session.Incarnation{}, err
	}
	operation := helperPrepare
	if local.fresh() {
		operation = helperPrepareWorkspace
	}
	arguments := []string{helperPath, operation, "--harness", string(r.Harness),
		"--max-bytes", strconv.FormatInt(p.config.MaxCheckpointBytes, 10)}
	if !local.fresh() {
		arguments = append(arguments, "--instruction-digest", r.InstructionDigest)
	}
	output, err := p.control(ctx, pod, runtimekube.CaptureContainer, arguments, data, 64<<10)
	if err != nil {
		return session.Incarnation{}, err
	}
	var meta checkpoint.Metadata
	if err = decode(output, &meta); err != nil || meta.Harness != r.Harness || (!local.fresh() && (meta.ThreadID != r.NativeUUID || meta.SHA256 != r.CheckpointDigest) || local.fresh() && (meta.ThreadID != "" || meta.SHA256 != local.WorkspaceDigest)) {
		return session.Incarnation{}, errors.New("placement: restored checkpoint metadata mismatch")
	}
	for name := range r.Ceilings {
		if err = p.ledger.Initialize(ctx, account(r, name)); err != nil {
			return session.Incarnation{}, err
		}
	}
	r, err = p.registry.Prepared(ctx, r.Reference, string(pod.UID))
	return inc(r), semantic(err)
}
func (p *Placement) ensureRun(ctx context.Context, r registry.Record) (*api.AgentRun, error) {
	caps := make([]api.CapabilityKind, 0, len(r.Ceilings))
	for c := range r.Ceilings {
		caps = append(caps, c)
	}
	slices.Sort(caps)
	task := r.Task
	if task == "" {
		task = fixedTask
	}
	wanted := &api.AgentRun{ObjectMeta: metav1.ObjectMeta{Namespace: p.config.Namespace, Name: r.IntendedRunName}, Spec: api.AgentRunSpec{TemplateRef: api.AgentTemplateReference{Name: p.config.TemplateName}, Task: task, Capabilities: caps}}
	// Only a registration with no run yet creates one: a bound run that is
	// gone is never created again (ADR 0067).
	if r.RunUID == "" {
		err := p.config.Kube.Create(ctx, wanted)
		if err == nil {
			return wanted, nil
		}
		if apierrors.IsInvalid(err) {
			return nil, invalidRun(wanted.Name, err)
		}
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	}
	var existing api.AgentRun
	if err := p.config.Kube.Get(ctx, client.ObjectKeyFromObject(wanted), &existing); err != nil {
		return nil, err
	}
	if existing.Spec.TemplateRef != wanted.Spec.TemplateRef || existing.Spec.Task != task || !slices.Equal(existing.Spec.Capabilities, caps) || len(existing.Spec.EventContext) != 0 || existing.Spec.Cancel || r.RunUID != "" && string(existing.UID) != r.RunUID {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	return &existing, nil
}

// invalidRun names the AgentRun fields the API server rejected, so an operator
// sees which bound or value failed. The wrapped error still satisfies
// apierrors.IsInvalid.
func invalidRun(name string, err error) error {
	var fields []string
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Details != nil {
		for _, cause := range status.Status().Details.Causes {
			if cause.Field != "" {
				fields = append(fields, cause.Field+": "+cause.Message)
			}
		}
	}
	if len(fields) == 0 {
		return fmt.Errorf("placement: AgentRun %s was rejected as invalid: %w", name, err)
	}
	return fmt.Errorf("placement: AgentRun %s was rejected as invalid (%s): %w", name, strings.Join(fields, "; "), err)
}

func semantic(err error) error {
	if errors.Is(err, registry.ErrConflict) || errors.Is(err, registry.ErrGone) {
		return &profile.Rejection{Code: profile.CodeConflict}
	}
	if errors.Is(err, registry.ErrExpired) {
		return &profile.Rejection{Code: profile.CodeExpired}
	}
	return err
}

var (
	_ session.Placement      = (*Placement)(nil)
	_ session.DialogObserver = (*Placement)(nil)
)
var _ session.TerminalPlacement = (*Placement)(nil)

func (p *Placement) validateInput(l session.Launch, initial bool) error {
	if workspace.ValidateIgnoredPaths(l.IncludeIgnored) != nil {
		return &profile.Rejection{Code: profile.CodeDenied}
	}
	if l.Harness != p.config.Harness || !idValid(l.ExecutionID) || !idValid(l.OperationID) || !idValid(l.AllocationID) || (!initial && !idValid(l.ThreadID) || initial && l.ThreadID != "") || l.Epoch == 0 || l.Placement != p.config.Name || (!initial && !digestValid(l.CheckpointDigest) || initial && l.CheckpointDigest != "") || l.InstructionDigest != p.config.InstructionDigest || len(l.Allowances) == 0 || len(l.Allowances) > 32 {
		return &profile.Rejection{Code: profile.CodeDenied}
	}
	if utf8.RuneCountInString(l.Task) > agentcontract.MaxTaskRunes || strings.ContainsRune(l.Task, 0) || l.Task != "" && (strings.TrimSpace(l.Task) == "" || !l.Harness.TakesTask()) {
		return &profile.Rejection{Code: profile.CodeDenied}
	}
	return nil
}
