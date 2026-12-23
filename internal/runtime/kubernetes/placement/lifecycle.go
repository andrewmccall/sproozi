package placement

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/boundedio"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	runtimekube "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errWriterFenceUnknown = errors.New("placement: writer fence remains unknown")

// errRunUnavailable is a read of a visit's Pod whose run is not the bound one
// or has no sandbox: queued, or ended before its sandbox started.
var errRunUnavailable = errors.New("placement: exact admitted run unavailable")

// podStopWait bounds a stop's wait for the native container to end after the
// supervisor's graceful handoff, within the stop's settle allowance
// (profile.StopBound). A container that has not ended by then leaves the stop
// unproven, and its retry waits again. Tests shorten it.
var podStopWait = time.Minute

// retained reads l's retained record and its session registration for an
// operation that starts or extends work. A record that contradicts itself or
// its registration is refused: nothing gains authority from it.
func (p *Placement) retained(ctx context.Context, l session.Launch) (retained, registry.Record, error) {
	return p.retainedRecord(ctx, l, true)
}

// observing reads them for an operation that only observes the visit:
// Inspect and Exited. A contradiction must not keep a visit from being
// listed, stopped, cancelled and removed, so these continue from the facts
// that hold, observing a forgotten fact again or reporting it unknown. They
// do not save the record to correct it, so it keeps its contradiction until
// an operation that ends the visit reads it; a save Inspect makes for its
// own reason, such as a fence it observes, writes the corrected record.
func (p *Placement) observing(ctx context.Context, l session.Launch) (retained, registry.Record, error) {
	local, r, err := p.retainedRecord(ctx, l, false)
	return local, r, forgiven(err)
}

// settling reads them for an operation that ends the visit: Stop and
// Abort. It continues as observing does, and first saves the record as
// corrected (ADR 0066).
func (p *Placement) settling(ctx context.Context, l session.Launch) (retained, registry.Record, error) {
	local, r, err := p.retainedRecord(ctx, l, false)
	if _, ok := errors.AsType[*contradiction](err); ok {
		return local, r, p.save(local, &r)
	}
	return local, r, err
}

// forgiven is err unless it is only a contradiction, which an operation
// that ends or observes the visit continues past.
func forgiven(err error) error {
	if _, ok := errors.AsType[*contradiction](err); ok {
		return nil
	}
	return err
}

// noted logs a contradiction in err once per contradiction and process, and
// returns err. The sweep for exited harnesses reads an active visit every
// few seconds; logging each read would repeat the line until it stops.
func (p *Placement) noted(err error) error {
	var contradicted *contradiction
	if !errors.As(err, &contradicted) {
		return err
	}
	if _, seen := p.contradictions.LoadOrStore(contradicted.Error(), struct{}{}); !seen {
		p.logf("Found that %v; operations that start work refuse it until the visit is stopped or cancelled", contradicted)
	}
	return err
}

// retainedRecord reads l's retained record and registration. With refuse, a
// contradiction is returned before anything changes; without, the read
// continues from the facts that hold and returns the contradiction last.
func (p *Placement) retainedRecord(ctx context.Context, l session.Launch, refuse bool) (retained, registry.Record, error) {
	local, loaded := p.load(l)
	var contradicted *contradiction
	if loaded != nil && (refuse || !errors.As(loaded, &contradicted)) {
		return local, registry.Record{}, loaded
	}
	local, r, err := p.registered(ctx, l, local)
	if err != nil && (refuse || !errors.As(err, &contradicted)) {
		return local, r, err
	}
	created := err
	local, err = local.check(&r)
	if err = p.noted(err); err != nil && refuse {
		return local, r, err
	}
	return local, r, errors.Join(loaded, created, err)
}

// adopt records the registration r in local, the record of r's launch,
// takes from r what its phase proves and saves the result, before anything
// else reads it. Create replays a registration that already exists, which
// may have moved on while this record was lost: saving the bare reference
// beside a stopped registration would be refused, and every later read with
// it. It returns the contradiction it corrected, if any, once saved.
func (p *Placement) adopt(local retained, r registry.Record) (retained, error) {
	local.Reference = r.Reference
	local, checked := local.check(&r)
	if err := p.save(local, &r); err != nil {
		return local, err
	}
	return local, p.noted(checked)
}

// registered reads, or creates, the registration local names, and checks
// that it is the registration of l, local's launch.
func (p *Placement) registered(ctx context.Context, l session.Launch, local retained) (retained, registry.Record, error) {
	if local.PreparationAborted {
		// An aborted preparation never creates its registration, and nothing
		// activates, stops or attaches to it: only AbortPreparation, which
		// does not come through here, may finish it.
		return local, registry.Record{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if local.Reference.UID == "" {
		ceilings, err := p.liveProfileInput(ctx, l, local.fresh())
		if err != nil {
			return local, registry.Record{}, err
		}
		registration := p.registration(l, ceilings)
		registration.WorkspaceDigest = local.WorkspaceDigest
		r, err := p.registry.Create(ctx, registration)
		if err != nil {
			return local, r, semantic(err)
		}
		local, err = p.adopt(local, r)
		return local, r, err
	}
	r, err := p.registry.Get(ctx, local.Reference)
	if err != nil {
		return local, r, semantic(err)
	}
	l = local.Launch
	// Only a first visit's registration gains a native UUID after its launch.
	thread := r.NativeUUID == l.ThreadID || local.fresh() && l.ThreadID == ""
	if r.Harness != p.config.Harness || l.Harness != r.Harness || r.Principal != p.config.Principal || r.TemplateName != p.config.TemplateName || r.Epoch != l.Epoch || r.IntendedRunName != runName(l) || r.OperationID != l.OperationID || r.SessionID != l.ExecutionID || r.WorkspaceDigest != local.WorkspaceDigest || r.Task != l.Task || !thread || r.CheckpointDigest != l.CheckpointDigest || r.InstructionDigest != l.InstructionDigest || !r.OriginalDeadline.Equal(l.Deadline) || !slices.Equal(r.IncludeIgnored, l.IncludeIgnored) || r.ProfileDigest != l.ProfileDigest || !ceilingsMatch(l, r.Ceilings) {
		return local, r, &profile.Rejection{Code: profile.CodeConflict}
	}
	return local, r, nil
}

// ceilingsMatch reports that a registration's ceilings are l's allowances. An
// exhausted allowance matches none: a zero ceiling is no limit.
func ceilingsMatch(l session.Launch, ceilings map[api.CapabilityKind]api.EndpointBudget) bool {
	if len(l.Allowances) != len(ceilings) {
		return false
	}
	for name, a := range l.Allowances {
		c, ok := ceilings[api.CapabilityKind(name)]
		if !ok || registry.Allowance(c) != a {
			return false
		}
	}
	return true
}
func (p *Placement) pod(ctx context.Context, r registry.Record) (*corev1.Pod, error) {
	run, err := p.readRun(ctx, r)
	if err != nil {
		return nil, err
	}
	return p.podOf(ctx, r, run)
}

// readRun reads the AgentRun r names.
func (p *Placement) readRun(ctx context.Context, r registry.Record) (*api.AgentRun, error) {
	var run api.AgentRun
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: r.IntendedRunName}, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// podOf reads the exact Pod of run, the AgentRun r names.
func (p *Placement) podOf(ctx context.Context, r registry.Record, run *api.AgentRun) (*corev1.Pod, error) {
	if string(run.UID) != r.RunUID || run.Status.Identity.SandboxName == "" {
		return nil, errRunUnavailable
	}
	var pod corev1.Pod
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.AgentNamespace, Name: run.Status.Identity.SandboxName}, &pod); err != nil {
		return nil, err
	}
	if r.PodUID != "" && string(pod.UID) != r.PodUID || pod.Labels[runtimekube.RunUIDLabel] != r.RunUID || pod.Labels[runtimekube.RunNamespaceLabel] != p.config.Namespace || pod.Spec.ServiceAccountName != run.Status.Identity.ServiceAccountName || string(pod.UID) == "" {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	return &pod, nil
}

// endingPod reads the exact Pod of a visit that is ending. Once the controller
// has released the visit's run, the run names no sandbox, but the writer-fence
// finalizer still keeps the Pod, whose status is the proof that its agent
// ended.
func (p *Placement) endingPod(ctx context.Context, r registry.Record) (*corev1.Pod, error) {
	pod, err := p.pod(ctx, r)
	if r.PodUID != "" && (errors.Is(err, errRunUnavailable) || apierrors.IsNotFound(err)) {
		return p.exactPod(ctx, r)
	}
	return pod, err
}

// abandonedPod reports a Pod whose deletion is overdue while its agent has not
// been seen to end, as on a lost node: nothing in it can still be asked to stop.
func abandonedPod(pod *corev1.Pod) bool {
	return !pod.DeletionTimestamp.IsZero() && time.Since(pod.DeletionTimestamp.Time) > podStopWait &&
		!sandboxpod.Observe(pod).Agent.Ended()
}

func (p *Placement) activePod(ctx context.Context, r registry.Record) (*corev1.Pod, error) {
	var run api.AgentRun
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: r.IntendedRunName}, &run); err != nil {
		return nil, err
	}
	if run.Spec.Cancel || run.Status.Phase != api.AgentRunPhaseRunning {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	if err := registry.RequireActive(ctx, p.config.Kube, &run, &r, p.config.AgentNamespace); err != nil {
		return nil, semantic(err)
	}
	return p.pod(ctx, r)
}

// startRound is how long one Prepare waits for its Pod to run. A start that
// takes longer is still pending, and its owner repeats it: one Prepare holds the
// launch's lock and a request, so its length is not the start's (ADR 0105).
const startRound = 10 * time.Second

// waitPod waits for r's Pod to run, for one round of the start, or for its
// agent to end. Both end at the execution's deadline, if it has one.
func (p *Placement) waitPod(ctx context.Context, r registry.Record, wantRunning bool) (*corev1.Pod, error) {
	until := deadline.At(r.OriginalDeadline)
	var round <-chan time.Time
	if wantRunning {
		round = time.After(p.startRound)
	} else {
		// A stop waits for a container whose supervisor has already ended
		// its harness, so it ends within seconds, deadline or not.
		until = deadline.At(until.Bound(time.Now(), podStopWait))
	}
	ctx, cancel := until.Context(ctx)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	waiting := "the cluster does not say how its sandbox is"
	for poll := 0; ; poll++ {
		run, runErr := p.readRun(ctx, r)
		var pod *corev1.Pod
		err := runErr
		if err == nil {
			pod, err = p.podOf(ctx, r, run)
		}
		if !wantRunning && errors.Is(err, errRunUnavailable) && r.PodUID != "" {
			pod, err = p.exactPod(ctx, r)
		}
		if err == nil {
			if wantRunning && podStarted(pod) {
				return pod, nil
			}
			if !wantRunning && sandboxpod.Observe(pod).Agent.Ended() {
				return pod, nil
			}
		}
		if err != nil && !apierrors.IsNotFound(err) && r.PodUID != "" {
			return nil, err
		}
		if wantRunning {
			// A start that can no longer get a running Pod would otherwise be
			// repeated until the deadline, or for ever without one (ADR 0067).
			// The run and Pod read above serve; the registration, which only
			// an administrator or a lost local record changes meanwhile, is
			// read once a second.
			refused := startRefusal(r, run, runErr, pod)
			if refused == nil && poll%registrationPolls == 0 {
				refused = p.registrationRefusal(ctx, r)
			}
			if refused != nil {
				return nil, refused
			}
			if runErr == nil {
				waiting = startWaits(run, pod)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-round:
			return nil, &session.StartPending{Reason: waiting}
		case <-ticker.C:
		}
	}
}

// podStarted reports that a visit can be prepared in pod: its agent and its
// checkpoint helper run.
func podStarted(pod *corev1.Pod) bool {
	seen := sandboxpod.Observe(pod)
	return seen.Agent.Running && seen.Capture.Running && !seen.Deleting
}

// startWaits says why a start that is not refused waits for run's Pod, which is
// pod if it exists.
func startWaits(run *api.AgentRun, pod *corev1.Pod) string {
	reason := "the cluster has not created its sandbox yet"
	if pod != nil {
		reason = sandboxpod.Waiting(pod)
	} else if ready := apimeta.FindStatusCondition(run.Status.Conditions, readyCondition); ready != nil &&
		ready.Status != metav1.ConditionTrue && ready.Message != "" {
		reason = ready.Message
	}
	return session.RefusalReason(reason)
}

// registrationPolls is how many of waitPod's 100-millisecond polls pass
// between its reads of the registration.
const registrationPolls = 10

// refuse is a start refusal with the reason format describes.
func refuse(format string, args ...any) error {
	return &session.StartRefused{Reason: session.RefusalReason(fmt.Sprintf(format, args...))}
}

// startRefused is the refusal of a start whose bound run can no longer get
// a running Pod, or nil while it still can: runRefusal of the run read now,
// then registrationRefusal.
func (p *Placement) startRefused(ctx context.Context, r registry.Record) error {
	run, err := p.readRun(ctx, r)
	if refused := runRefusal(r, run, err); refused != nil {
		return refused
	}
	return p.registrationRefusal(ctx, r)
}

// startRefusal is runRefusal, or the refusal of a start whose Pod, if it was
// read, can no longer run it: the Pod is being deleted, or its agent or its
// checkpoint helper ended, and neither is ever started again. A run whose agent
// alone ended goes on while the helper runs, so nothing else ends such a start.
func startRefusal(r registry.Record, run *api.AgentRun, err error, pod *corev1.Pod) error {
	if refused := runRefusal(r, run, err); refused != nil || pod == nil {
		return refused
	}
	return podRefusal(pod)
}

// podRefusal is the refusal of a start whose Pod can no longer run it, or nil.
func podRefusal(pod *corev1.Pod) error {
	seen := sandboxpod.Observe(pod)
	switch {
	case seen.Deleting:
		return refuse("sandbox Pod %s was deleted before the session started", pod.Name)
	case seen.Agent.Terminated != nil:
		return refuse("the agent in sandbox Pod %s ended with exit code %d before the session started",
			pod.Name, seen.Agent.Terminated.ExitCode)
	case seen.Capture.Terminated != nil:
		return refuse("the checkpoint helper in sandbox Pod %s ended with exit code %d before the session started",
			pod.Name, seen.Capture.Terminated.ExitCode)
	}
	return nil
}

// runRefusal is the refusal of a start whose bound run, read as run or
// failing with err, can no longer get a running Pod, or nil while it still
// can. A run can no longer get one once it is terminal, cancelled, deleted
// or replaced: the controller creates a Pod only for a live run that a bound
// registration names. A run that is queued under a cap, admitted while a
// ResourceQuota refuses its Pod, or that named a Pod not yet created, can
// still get one, so it is not refused. A read that fails is no evidence
// either way: the wait reads again.
func runRefusal(r registry.Record, run *api.AgentRun, err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return refuse("AgentRun %s was deleted before its sandbox started", r.IntendedRunName)
	case err != nil:
		return nil
	case string(run.UID) != r.RunUID:
		return refuse("AgentRun %s was replaced before its sandbox started: it now has UID %s, not %s",
			r.IntendedRunName, run.UID, r.RunUID)
	case run.Status.Phase.IsTerminal():
		return refuse("%s", runEnded(run))
	case run.Spec.Cancel:
		return refuse("AgentRun %s was cancelled before its sandbox started", r.IntendedRunName)
	}
	return nil
}

// registrationRefusal is the refusal of a start whose registration has left
// Creating and Bound, or was deleted, or nil. While Prepare holds the
// launch's lock nothing in the executor changes it: only an administrator,
// or another executor's abort of a launch whose local record was lost,
// does. A read that fails is no evidence either way.
func (p *Placement) registrationRefusal(ctx context.Context, r registry.Record) error {
	current, err := p.registry.Get(ctx, r.Reference)
	switch {
	case errors.Is(err, registry.ErrGone):
		return refuse("the session registration for AgentRun %s was deleted before its sandbox started", r.IntendedRunName)
	case err != nil:
		return nil
	case current.Phase != registry.Creating && current.Phase != registry.Bound:
		return neverStarts(current)
	}
	return nil
}

// neverStarts is the refusal of a start whose registration r has left Creating
// and Bound.
func neverStarts(r registry.Record) error {
	return refuse("the session registration for AgentRun %s is %s, so its sandbox can never start", r.IntendedRunName, r.Phase)
}

// abortedRefusal is the refusal of a launch whose preparation local's
// tombstone records as aborted. It says what became of the run the
// registration bound, as a waiting Prepare would: deleted, replaced, ended
// or cancelled, or that the registration was deleted; when none of these
// can be read, only that the preparation was aborted.
func (p *Placement) abortedRefusal(ctx context.Context, local retained) error {
	name := runName(local.Launch)
	if local.Reference.UID != "" {
		r, err := p.registry.Get(ctx, local.Reference)
		if errors.Is(err, registry.ErrGone) {
			return refuse("the session registration for AgentRun %s was deleted before its sandbox started", name)
		}
		if err == nil && r.RunUID != "" {
			run, err := p.readRun(ctx, r)
			if refused := runRefusal(r, run, err); refused != nil {
				return refused
			}
		}
	}
	return refuse("the preparation of AgentRun %s was aborted before its sandbox started", name)
}

// runEnded says how a terminal run ended before its sandbox started, with
// the reason and message of its Ready condition when it has one.
func runEnded(run *api.AgentRun) string {
	how := map[api.AgentRunPhase]string{api.AgentRunPhaseFailed: "failed", api.AgentRunPhaseTimedOut: "timed out",
		api.AgentRunPhaseCancelled: "was cancelled", api.AgentRunPhaseSucceeded: "succeeded"}[run.Status.Phase]
	s := fmt.Sprintf("AgentRun %s %s before its sandbox started", run.Name, how)
	if ready := apimeta.FindStatusCondition(run.Status.Conditions, readyCondition); ready != nil && ready.Reason != "" {
		s += ": " + ready.Reason
		if ready.Message != "" {
			s += ": " + ready.Message
		}
	}
	return s
}

// abortedObservation is Inspect's observation of l when its preparation was
// aborted, and false for any other launch; load refuses another launch of
// the allocation. An aborted preparation is always preparing, even once its
// abort has settled: only AbortPreparation proves that nothing runs, which
// a coordinator still pending on the launch reaches through Prepare's
// refusal, so Inspect claims no more than that (ADR 0067). A registration
// that may have had authority, not cancelled or cancelled with spent usage,
// is left to the existing path, which answers conflict.
func (p *Placement) abortedObservation(ctx context.Context, l session.Launch) (session.Observation, bool) {
	local, err := p.load(l)
	if err != nil || !local.PreparationAborted {
		return session.Observation{}, false
	}
	o := session.Observation{Launch: local.Launch, State: session.PlacementPreparing}
	if local.Reference.UID == "" {
		return o, true
	}
	r, err := p.registry.Get(ctx, local.Reference)
	switch {
	case err != nil, r.Phase == registry.Creating, r.Phase == registry.Bound, r.Phase == registry.Prepared,
		r.Phase == registry.Cancelled && unspent(r.Receipt):
		return o, true
	}
	return session.Observation{}, false
}

// readyCondition is the AgentRun condition that carries the controller's
// reason for the run's phase.
const readyCondition = "Ready"

func (p *Placement) Activate(ctx context.Context, l session.Launch, i session.Incarnation) error {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return err
	}
	defer unlock()
	local, r, err := p.retained(ctx, l)
	if err != nil {
		return err
	}
	if _, err = p.liveProfileInput(ctx, local.Launch, local.fresh()); err != nil {
		return err
	}
	if inc(r) != i {
		return &profile.Rejection{Code: profile.CodeConflict}
	}
	if r.Phase != registry.Prepared && r.Phase != registry.Active {
		return &profile.Rejection{Code: profile.CodeConflict}
	}
	pod, err := p.pod(ctx, r)
	if err != nil {
		return err
	}
	if seen := sandboxpod.Observe(pod); !seen.Agent.Running || seen.Deleting {
		return errors.New("placement: inert worker unavailable")
	}
	// This record change enables only the already bound worker, never a new Run.
	if _, err = p.registry.Activate(ctx, r.Reference); err != nil {
		return semantic(err)
	}
	output, err := p.native(pod)(ctx, harness.NativeActivate)
	if err != nil {
		return err
	}
	if local.fresh() {
		_, err = harness.DecodeInitialNativeReply(output, harness.NativeActivate, harness.NativeActive, r.NativeUUID)
		return err
	}
	_, err = harness.DecodeNativeReply(output, harness.NativeActivate, harness.NativeActive, local.Launch.ThreadID)
	return err
}

// startingPod reads the Pod of a bound start and, while a Prepare of it would only
// wait, why. It gives no reason when a Prepare would prepare the visit or refuse
// it (ADR 0067), so the coordinator calls one.
func (p *Placement) startingPod(ctx context.Context, local retained, r registry.Record) (*corev1.Pod, string, error) {
	run, err := p.readRun(ctx, r)
	if err != nil {
		return nil, "", err
	}
	pod, err := p.podOf(ctx, r, run)
	if startRefusal(r, run, nil, pod) != nil || pod != nil && podStarted(pod) || p.deniedNow(ctx, local) {
		return pod, "", err
	}
	return pod, startWaits(run, pod), err
}

// runningPod reads the Pod of a visit that was prepared. It is a refusal when
// the visit can never run there again: the Pod is gone, being deleted or ended,
// or its run ended. A read that fails shows none of these and is returned as it is.
func (p *Placement) runningPod(ctx context.Context, r registry.Record) (*corev1.Pod, error) {
	run, runErr := p.readRun(ctx, r)
	if runErr != nil && !apierrors.IsNotFound(runErr) {
		return nil, runErr
	}
	pod, err := p.exactPod(ctx, r)
	if apierrors.IsNotFound(err) {
		return nil, refuse("sandbox Pod %s was gone before the session started", runtimekube.RunName(types.UID(r.RunUID)))
	}
	if err != nil {
		return nil, err
	}
	if err = podRefusal(pod); err != nil {
		return nil, err
	}
	if err = runRefusal(r, run, runErr); err != nil {
		return nil, err
	}
	return p.podOf(ctx, r, run)
}

// deniedNow reports a launch that the executor, its template or its policy no
// longer admits, so that a Prepare would refuse it whatever its Pod does.
func (p *Placement) deniedNow(ctx context.Context, local retained) bool {
	_, _, err := p.checkLaunch(ctx, local.Launch, local.fresh())
	_, denied := errors.AsType[*profile.Rejection](err)
	return denied
}

func (p *Placement) Inspect(ctx context.Context, l session.Launch) (session.Observation, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Observation{}, err
	}
	defer unlock()
	if o, aborted := p.abortedObservation(ctx, l); aborted {
		return o, nil
	}
	local, r, err := p.observing(ctx, l)
	if os.IsNotExist(err) {
		var cm corev1.ConfigMap
		lookupErr := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: registry.NameForRun(runName(l))}, &cm)
		if apierrors.IsNotFound(lookupErr) {
			return session.Observation{Launch: l, State: session.PlacementAbsent}, nil
		}
		if lookupErr != nil {
			return session.Observation{}, lookupErr
		}
		return session.Observation{Launch: l, State: session.PlacementUnknown}, nil
	}
	if err != nil {
		return session.Observation{}, err
	}
	l = local.Launch
	o := session.Observation{Launch: l, Incarnation: inc(r), State: session.PlacementUnknown}
	switch r.Phase {
	case registry.Creating:
		// Observation never creates a Run or invokes a restore helper. Recovery
		// explicitly calls Prepare again; cancellation needs an observed identity.
		o.State = session.PlacementPreparing
	case registry.Bound:
		if r.PodUID == "" {
			o.Incarnation = session.Incarnation{}
		}
		pod, waiting, err := p.startingPod(ctx, local, r)
		o.Waiting = waiting
		if apierrors.IsNotFound(err) || r.PodUID == "" && errors.Is(err, errRunUnavailable) {
			// No Pod is bound yet.
			o.State = session.PlacementPreparing
			return o, nil
		}
		if err != nil {
			o.Waiting = ""
			return o, err
		}
		r, err = p.registry.BindPod(ctx, r.Reference, string(pod.UID))
		if err != nil {
			return o, semantic(err)
		}
		o.Incarnation, o.State = inc(r), session.PlacementPreparing
	case registry.Prepared:
		return p.inspectPrepared(ctx, r, o)
	case registry.Active:
		pod, err := p.activePod(ctx, r)
		if err != nil || podRefusal(pod) != nil {
			return p.inspectEnding(ctx, r, o, err)
		}
		if !sandboxpod.Observe(pod).Agent.Running {
			return o, nil
		}
		data, err := p.native(pod)(ctx, harness.NativeStatus)
		if err != nil {
			return o, err
		}
		_, activeErr := harness.DecodeNativeReply(data, harness.NativeStatus, harness.NativeActive, l.ThreadID)
		if local.fresh() {
			_, activeErr = harness.DecodeInitialNativeReply(data, harness.NativeStatus, harness.NativeActive, r.NativeUUID)
		}
		if activeErr == nil {
			o.State = session.PlacementActive
		} else if _, err := harness.DecodeNativeReply(data, harness.NativeStatus, harness.NativePrepared, l.ThreadID); err == nil {
			o.State = session.PlacementPrepared
		}
	case registry.Stopped, registry.Cancelled:
		return p.inspectStopped(ctx, local, r, o)
	case registry.Stopping: // Stop replay seals/captures the same retained execution.
	}
	return o, nil
}

// inspectPrepared observes a visit that was prepared and not activated.
func (p *Placement) inspectPrepared(ctx context.Context, r registry.Record, o session.Observation) (session.Observation, error) {
	pod, err := p.runningPod(ctx, r)
	if errors.Is(err, session.ErrStartRefused) {
		// Prepare says why it can never start (ADR 0105).
		o.State = session.PlacementPreparing
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if !sandboxpod.Observe(pod).Agent.Running {
		return o, nil
	}
	data, err := p.native(pod)(ctx, harness.NativeStatus)
	if err != nil {
		return o, err
	}
	if _, err := harness.DecodeNativeReply(data, harness.NativeStatus, harness.NativePrepared, o.Launch.ThreadID); err == nil {
		o.State = session.PlacementPrepared
	}
	return o, nil
}

// inspectEnding observes an activated visit whose Pod could not be used, for
// err if there is one. While its Pod is going, ended or gone it is still active:
// the session may have been used there, and its stop says what was lost.
func (p *Placement) inspectEnding(ctx context.Context, r registry.Record, o session.Observation, err error) (session.Observation, error) {
	if _, ended := p.runningPod(ctx, r); errors.Is(ended, session.ErrStartRefused) {
		o.State, err = session.PlacementActive, nil
	}
	return o, err
}

// Both terminal registry phases still require trusted physical evidence. Only a
// graceful stop also has a newly captured checkpoint; cancellation may retain
// unknown usage or the last previously committed artifact.
func (p *Placement) inspectStopped(ctx context.Context, local retained, r registry.Record, o session.Observation) (session.Observation, error) {
	fenced, err := p.physicalFence(ctx, &local, r)
	if err != nil {
		return o, err
	}
	if !fenced {
		if r.Phase == registry.Stopped {
			return o, errWriterFenceUnknown
		}
		// Prepare refuses it, so a pending start repeats its abort.
		o.State = session.PlacementPreparing
		return o, nil
	}
	stopped := cancelledStopped(local, r)
	if r.Phase == registry.Stopped {
		stopped, err = p.stopped(local, r)
		if err != nil {
			return o, err
		}
	}
	o.State, o.Stopped = session.PlacementStopped, &stopped
	return o, nil
}
func (p *Placement) Stop(ctx context.Context, l session.Launch, i session.Incarnation) (session.Stopped, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Stopped{}, err
	}
	defer unlock()
	local, r, err := p.settling(ctx, l)
	if err != nil {
		return session.Stopped{}, err
	}
	if inc(r) != i {
		return session.Stopped{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if r.Phase == registry.Stopped {
		fenced, err := p.physicalFence(ctx, &local, r)
		if err != nil || !fenced {
			return session.Stopped{}, errors.Join(err, errWriterFenceUnknown)
		}
		if err = p.finishStopped(ctx, local, r); err != nil {
			return session.Stopped{}, err
		}
		return p.stopped(local, r)
	}
	pod, err := p.endingPod(ctx, r)
	if err != nil {
		return session.Stopped{}, err
	}
	if abandonedPod(pod) {
		return session.Stopped{}, errWriterFenceUnknown
	}
	local, r, err = p.quietSource(ctx, local, r, pod)
	if err != nil {
		return session.Stopped{}, err
	}
	r, err = p.registry.Stop(ctx, r.Reference)
	if err != nil {
		return session.Stopped{}, semantic(err)
	}
	if !sandboxpod.Observe(pod).Agent.Ended() {
		pod, err = p.waitPod(ctx, r, false)
		if err != nil {
			return session.Stopped{}, err
		}
	}
	fenced, err := p.physicalFence(ctx, &local, r)
	if err != nil || !fenced {
		return session.Stopped{}, errors.Join(err, errWriterFenceUnknown)
	}

	seals := make(map[api.CapabilityKind]budget.TrustedUsage, len(r.Ceilings))
	for name := range r.Ceilings {
		seal, err := p.ledger.Seal(ctx, account(r, name))
		if err != nil {
			fenced := session.Stopped{Launch: local.Launch, Incarnation: inc(r), ActualStopped: true, ThreadID: local.thread(r)}
			return fenced, fmt.Errorf("%w: %w", session.ErrUsageUnsealed, err)
		}
		seals[name] = seal
	}
	seen := sandboxpod.Observe(pod)
	if !seen.Agent.Ended() || !seen.Capture.Running && !seen.Capture.Ended() {
		return session.Stopped{}, errors.New("placement: exact stopped writer and capture helper unavailable")
	}
	helperEnded := seen.Capture.Ended()
	switch {
	case local.Kept != 0:
		// Decided before the stop was interrupted.
	case helperEnded:
		local, err = p.keepWithoutHelper(local, r)
	default:
		local, err = p.keep(ctx, local, r, pod)
	}
	if err != nil {
		return session.Stopped{}, err
	}
	r, err = p.registry.CompleteStop(ctx, r.Reference, local.OutputDigest, seals)
	if err != nil {
		return session.Stopped{}, semantic(err)
	}
	s, err := p.stopped(local, r)
	if err != nil {
		return s, err
	}
	if !helperEnded {
		if err = p.finish(ctx, local, r, pod); err != nil {
			return session.Stopped{}, err
		}
	}
	if err = p.releaseWriterFence(ctx, local, r); err != nil {
		return session.Stopped{}, err
	}
	return s, nil
}

// quietSource persists the safe-turn handoff before revoking gateway access.
// Revocation while a turn has outstanding upstream/tools could prevent that turn
// completing. A retained quiet marker permits retries without reopening grants.
// A first visit binds its genuine native UUID on the exact admitted writer
// during the handoff; the caller's empty identity can never select it.
func (p *Placement) quietSource(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) (retained, registry.Record, error) {
	if r.Phase != registry.Active && r.Phase != registry.Stopping {
		return local, r, &profile.Rejection{Code: profile.CodeConflict}
	}
	if local.NativeQuiet {
		return local, r, nil
	}
	if !harness.ProvesCompletion(r.Harness) && r.Phase == registry.Stopping && !sandboxpod.Observe(pod).Agent.Ended() {
		return local, r, fmt.Errorf("placement: %s graceful completion acknowledgement unavailable", r.Harness)
	}
	switch {
	case sandboxpod.Observe(pod).Agent.Ended():
		var err error
		if local, r, err = p.ended(ctx, local, r, pod); err != nil {
			return local, r, err
		}
	case r.Phase == registry.Stopping:
		data, err := p.native(pod)(ctx, harness.NativeStatus)
		if err != nil {
			return local, r, err
		}
		reply, err := harness.DecodeNativeReply(data, harness.NativeStatus, harness.NativeStopped, local.thread(r))
		if err != nil || local.thread(r) == "" && !reply.Turnless {
			return local, r, errors.New("placement: revoked source quiescence remains unknown")
		}
		local.Turnless = local.thread(r) == ""
	default:
		bind := func(ctx context.Context, thread string) (err error) {
			local, r, err = p.bindThread(ctx, local, r, thread)
			return err
		}
		thread, err := harness.QuiesceNative(ctx, p.native(pod), local.thread(r), local.Launch.Deadline, bind,
			func(ctx context.Context, thread string) error { return p.checkFits(ctx, local, pod, thread) })
		switch {
		case err == nil:
			// Only a turnless first visit quiesces without a bound thread;
			// it has no conversation to capture (ADR 0032).
			local.Turnless = thread == ""
		case errors.Is(err, harness.ErrQuiesceUnacknowledged) && harness.ProvesCompletion(r.Harness) && ctx.Err() == nil:
			// The reply is usually lost because the container ended first,
			// as on Docker: the container's end decides.
			ended, ok := p.endsWithin(ctx, r, lostReplyWait)
			if !ok {
				return local, r, err
			}
			if local, r, err = p.ended(ctx, local, r, ended); err != nil {
				return local, r, err
			}
		default:
			return local, r, err
		}
	}
	local.NativeQuiet = true
	return local, r, p.save(local, &r)
}

// ended settles a stop of a visit whose native container already ended, once
// a stop was requested. A harness whose state proves completion, whose
// supervisor exited 0 and whose output, read in full, holds no exit report
// was stopped by a graceful quiesce: this placement asked for it and lost the
// reply, as the Docker placement treats a lost reply. The supervisor writes a
// report for every other ending (ADR 0038). Anything else is an exit
// (recordExit). A Claude Code container never proves its turn, so a lost
// reply there is an exit, as on Docker (ADR 0011).
//
// A first visit that ended before any turn has no conversation to capture (ADR
// 0032).
func (p *Placement) ended(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) (retained, registry.Record, error) {
	if local.Exited == nil {
		var code int32 // the caller saw the native container end
		if ended := sandboxpod.Observe(pod).Agent.Terminated; ended != nil {
			code = ended.ExitCode
		}
		logs, logErr := p.exec.Logs(ctx, pod.Namespace, pod.Name, nativeContainer)
		graceful := harness.ProvesCompletion(r.Harness) && code == 0 && logErr == nil &&
			!bytes.Contains(logs, []byte(harness.NativeExitReportPrefix))
		if !graceful {
			var err error
			if local, r, err = p.recordExit(ctx, local, r, code, logs, logErr); err != nil {
				return local, r, err
			}
		}
	}
	local.Turnless = local.thread(r) == ""
	return local, r, nil
}

// helperEndWait bounds a stop's wait, after its finish exec failed, for a
// read of the Pod to show the checkpoint helper ended. The helper ends within
// its own reply grace (finishReplyGrace in cmd/checkpoint, 10 seconds) of the
// request, and the kubelet reports a container's end at its next relist,
// about a second later; the caller's context still ends the wait sooner.
const helperEndWait = 15 * time.Second

// lostReplyWait bounds a stop's wait, after its quiesce reply was lost, for
// the native container to be seen to end, as the Docker placement waits for
// its agent container. Tests shorten it.
var lostReplyWait = 10 * time.Second

// endsWithin reports the visit's Pod once its native container is seen to
// end within wait.
func (p *Placement) endsWithin(ctx context.Context, r registry.Record, wait time.Duration) (*corev1.Pod, bool) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if pod, err := p.endingPod(ctx, r); err == nil && sandboxpod.Observe(pod).Agent.Ended() {
			return pod, true
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-ticker.C:
		}
	}
}

// recordExit keeps what the supervisor reported when its harness ended
// without a graceful stop, as the Docker placement does: the report in the
// native container's last output lines, or the container's exit code when
// there is none, with the deadline then decided by this host's clock. An
// interactive visit binds the thread it had open, so the stop can still
// checkpoint that conversation (ADR 0101). A task's binds one only when its
// harness's state proves completion.
func (p *Placement) recordExit(ctx context.Context, local retained, r registry.Record, code int32, logs []byte, logErr error) (retained, registry.Record, error) {
	report := harness.NativeExitReport{Code: int(code)}
	if logErr == nil {
		if reported, ok := harness.ParseNativeExitReport(logs); ok {
			report = reported
		}
	}
	exit := &session.Exit{Code: report.Code, Output: report.Output, Cause: report.Cause}
	switch report.Cause {
	case harness.NativeExitDeadline:
		exit.Deadline = true
	case harness.NativeExitSelf, harness.NativeExitFailed:
	default:
		exit.Deadline = deadline.At(local.Launch.Deadline).Passed(time.Now())
	}
	if (harness.ProvesCompletion(r.Harness) || local.Launch.Task == "") &&
		report.Thread != "" && report.Thread != local.thread(r) {
		var err error
		if local, r, err = p.bindThread(ctx, local, r, report.Thread); err != nil {
			return local, r, err
		}
	}
	local.Exited, local.Open = exit, report.Open
	return local, r, p.save(local, &r)
}

// bindThread records the conversation this visit's own stop or exit reported.
// Nothing else may change it. A first visit's is bound in its registration; a
// resumed visit's registration keeps the launch's, and the retained record
// names the one it ended in.
func (p *Placement) bindThread(ctx context.Context, local retained, r registry.Record, thread string) (retained, registry.Record, error) {
	if local.fresh() {
		bound, err := p.registry.BindNative(ctx, r.Reference, thread)
		if err != nil {
			return local, r, semantic(err)
		}
		return local, bound, nil
	}
	local.Thread = thread
	return local, r, p.save(local, &r)
}

// Exited reports whether an active visit's native container ended without a
// stop being requested: its harness exited on its own or at its deadline.
// Stopping the visit then reports the exit. A Pod that is gone, or whose
// deletion never finished, is reported too: its stop cannot be proven, and
// failing to prove it is what its owner must see, not an active session. A visit another operation holds,
// such as a stop in progress, is being acted on: Exited reports no exit
// rather than wait for it.
func (p *Placement) Exited(ctx context.Context, l session.Launch, i session.Incarnation) (bool, error) {
	pod, gone, err := p.unstoppedPod(ctx, l, i)
	return gone || pod != nil && agentEnded(pod), err
}

// agentEnded reports that nothing of the agent's runs in its Pod any more.
func agentEnded(pod *corev1.Pod) bool {
	return sandboxpod.Observe(pod).Agent.Ended() || abandonedPod(pod)
}

// OpenDialog asks the active visit's supervisor what only its person can end
// and a stop would wait for. It holds no lock while it asks, and asks nothing
// of a visit another operation holds.
func (p *Placement) OpenDialog(ctx context.Context, l session.Launch, i session.Incarnation) (string, error) {
	pod, _, err := p.unstoppedPod(ctx, l, i)
	if pod == nil || agentEnded(pod) {
		return "", err
	}
	return harness.NativeDialog(ctx, p.native(pod))
}

// unstoppedPod is the Pod of an active visit no stop has quieted, or nil when the
// visit is not active or another operation holds it. gone: the visit is active
// and its Pod no longer exists.
func (p *Placement) unstoppedPod(ctx context.Context, l session.Launch, i session.Incarnation) (pod *corev1.Pod, gone bool, err error) {
	unlock, busy, err := p.tryLockOperation(l)
	if err != nil || busy {
		return nil, false, err
	}
	defer unlock()
	local, r, err := p.observing(ctx, l)
	if err != nil {
		return nil, false, err
	}
	if inc(r) != i {
		return nil, false, &profile.Rejection{Code: profile.CodeConflict}
	}
	if r.Phase != registry.Active || local.NativeQuiet {
		return nil, false, nil
	}
	pod, err = p.endingPod(ctx, r)
	if apierrors.IsNotFound(err) {
		return nil, true, nil
	}
	return pod, false, err
}

// native runs fixed supervisor operations on the exact admitted native container.
func (p *Placement) native(pod *corev1.Pod) harness.NativeControl {
	return func(ctx context.Context, op harness.NativeOp) ([]byte, error) {
		return p.control(ctx, pod, nativeContainer, []string{nativePath, string(op)}, nil, 64<<10)
	}
}

// captureArgs is one capture command of the checkpoint helper over the visit's
// workspace.
func (p *Placement) captureArgs(l session.Launch, operation string, more ...string) []string {
	args := append([]string{helperPath, operation, "--workspace", "/workspace/session/workspace",
		"--max-bytes", strconv.FormatInt(p.config.MaxCheckpointBytes, 10)}, more...)
	for _, name := range l.IncludeIgnored {
		args = append(args, "--include-ignored", name)
	}
	return args
}

// olderHelper reports a command that failed as every command of a helper
// older than the result codes, or than that command, does.
func olderHelper(err error) bool {
	var failed *commandFailed
	return errors.As(err, &failed) && failed.exited && failed.code == 1
}

// captureFiles retains the workspace the stopped visit left, with the
// conversation it started from, if any. A helper too old to do so keeps
// nothing of the visit, as before there was such a command.
func (p *Placement) captureFiles(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) (retained, error) {
	if local.OutputDigest != "" || local.FilesDigest != "" {
		return local, nil
	}
	l := local.Launch
	files, err := checkpoint.CaptureTwice(func() ([]byte, error) {
		return p.control(ctx, pod, runtimekube.CaptureContainer, p.captureArgs(l, helperCaptureFiles), nil, p.config.MaxCheckpointBytes)
	})
	if olderHelper(err) {
		return local, fmt.Errorf("%w: the capture helper cannot save files alone", session.ErrUncapturable)
	}
	if err != nil {
		return local, captureFailure(err)
	}
	if local.fresh() {
		if err = p.atomic(p.artifactPath(l.AllocationID, "files"), files); err != nil {
			return local, err
		}
		local.FilesDigest = fmt.Sprintf("%x", sha256.Sum256(files))
		return p.retain(local, r, session.KeptFiles, "")
	}
	input, err := p.readArtifact(l.AllocationID, "input")
	if err != nil {
		return local, err
	}
	data, meta, err := checkpoint.WithFiles(input, files, p.config.MaxCheckpointBytes)
	if err != nil {
		return local, fmt.Errorf("%w: %w", session.ErrUncapturable, err)
	}
	if err = p.atomic(p.artifactPath(l.AllocationID, "output"), data); err != nil {
		return local, err
	}
	return p.retain(local, r, session.KeptFiles, meta.SHA256)
}

// retain records what the stop kept, and is the only place that does: the
// checkpoint, the conversation it holds and what was lost are saved together, so
// they always agree, and no repeat of the stop decides again. Only a capture holds the conversation the visit ended in;
// anything else has the one it started from.
func (p *Placement) retain(local retained, r registry.Record, k session.Kept, digest string) (retained, error) {
	local.Exited.Kept(local.Launch, k, local.Open)
	if k != session.KeptCapture {
		local.Thread = ""
	}
	local.OutputDigest, local.Kept = digest, k
	return local, p.save(local, &r)
}

// captureCommand runs the helper's capture, or its check, of the visit's work:
// its workspace and its conversation, whose turn unended may lack its end.
func (p *Placement) captureCommand(ctx context.Context, l session.Launch, pod *corev1.Pod, thread string, unended harness.UnendedTurn,
	maxOutput int64, command string, options ...string) ([]byte, error) {
	directory, err := harness.NativeDirectory(l.Harness)
	if err != nil {
		return nil, err
	}
	options = append(options, "--harness", string(l.Harness), "--home", "/workspace/session/"+directory,
		"--thread", thread, "--instruction-digest", l.InstructionDigest)
	if unended != "" {
		options = append(options, "--unended-turn", string(unended))
	}
	return p.control(ctx, pod, runtimekube.CaptureContainer, p.captureArgs(l, command, options...), nil, maxOutput)
}

// overLimit is what a stop waits for when only a higher limit saves the work.
const overLimit = "a higher maxCheckpointBytes in the cluster executor's configuration: ask the administrator to " +
	"raise it and restart the executor, then stop again"

// noRoom is what a stop waits for when the session's volume is too full for the
// copy of Git's objects that a capture makes.
func noRoom(pod *corev1.Pod) string {
	return "room to copy the Git history: ask the administrator to delete workspace files in Pod " + pod.Name +
		", then stop again"
}

// checkFits holds the stop of a harness that still runs when a higher limit, or
// more room, would save the work, as the Docker placement does.
func (p *Placement) checkFits(ctx context.Context, local retained, pod *corev1.Pod, thread string) error {
	return session.HoldUntilItSaves(ctx, local.Launch, session.Remedies{Limit: overLimit, Room: noRoom(pod)}, func(ctx context.Context) (checkpoint.Fit, error) {
		data, err := p.captureCommand(ctx, local.Launch, pod, thread, local.Launch.UnendedTurn(), 1<<10, helperCheck,
			"--most-bytes", strconv.FormatInt(session.MaxRaisedCheckpointBytes, 10))
		var fit checkpoint.Fit
		if err == nil {
			fit, err = checkpoint.ParseFit(data)
		}
		if err != nil || fit != checkpoint.FitSaves {
			p.logf("Checked whether visit %s of execution %s can be saved: %s %v", local.Launch.AllocationID, local.Launch.ExecutionID, fit, err)
		}
		return fit, err
	})
}

// capture retains the stopped visit's checkpoint.
func (p *Placement) capture(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) (retained, error) {
	if local.OutputDigest != "" {
		return local, nil
	}
	l, thread := local.Launch, local.thread(r)
	take := func(command string, unended harness.UnendedTurn) ([]byte, error) {
		return checkpoint.CaptureTwice(func() ([]byte, error) {
			return p.captureCommand(ctx, l, pod, thread, unended, p.config.MaxCheckpointBytes, command)
		})
	}
	unended := l.UnendedTurn()
	var data []byte
	var err error
	if unended != "" {
		data, err = take(helperCaptureInterrupted, unended)
	}
	if unended == "" || olderHelper(err) {
		data, err = take(helperCapture, "")
	}
	if err != nil {
		return local, captureFailure(err)
	}
	// What came back is the fenced state's checkpoint: a failure of these
	// checks is the state's, and capturing again finds the same.
	meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
	if err != nil || meta.Harness != l.Harness || meta.ThreadID != thread {
		return local, fmt.Errorf("%w: placement: captured checkpoint invalid", session.ErrUncapturable)
	}
	if err = checkpoint.ValidateContinuity(data, l.Harness, l.InstructionDigest, p.config.MaxCheckpointBytes); err != nil {
		return local, fmt.Errorf("%w: %w", session.ErrUncapturable, err)
	}
	if err = p.atomic(p.artifactPath(l.AllocationID, "output"), data); err != nil {
		return local, err
	}
	return p.retain(local, r, session.KeptCapture, meta.SHA256)
}

// captureFailure maps a failed capture command onto the shared rule
// (session.FallsBack, ADR 0083). The helper's checkpoint.ExitStateRefused is
// a refusal of the fenced state, session.ErrUncapturable. Its
// ExitCaptureFailed, an exec or stream failure, a killed helper and any other
// code fail the stop, and its retry captures again. Code 1 is what a helper
// image older than the codes returns for every failure, which cannot be told
// apart: this placement fails the stop for it, as it did before the codes,
// and a newer image says which it is. The legacy mapping goes once images
// older than the codes are no longer supported.
func captureFailure(err error) error {
	var failed *commandFailed
	if errors.Is(err, checkpoint.ErrStateRefused) ||
		errors.As(err, &failed) && failed.exited && failed.code == checkpoint.ExitStateRefused {
		return fmt.Errorf("%w: the capture helper refused the stopped state", session.ErrUncapturable)
	}
	return err
}

// keep retains what the fenced visit keeps, by the rule every placement
// shares (session.StopKeeps, ADR 0083). An interactive first visit with no
// conversation keeps its files as the session's workspace. An exited
// harness whose captured state does not validate keeps less instead of
// failing the stop on every retry (session.FallsBack), and the discard is
// logged; every other capture failure fails the stop, and its retry captures
// again. A resumed visit's fallback is retained before the receipt is
// recorded: only a failure of the fenced state reaches it, which a retry
// would meet again.
func (p *Placement) keep(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) (retained, error) {
	end := session.VisitEnd{First: local.fresh(), Turnless: local.Turnless, Exited: local.Exited != nil,
		ProvesCompletion: harness.ProvesCompletion(r.Harness), Conversation: local.thread(r) != "",
		Interactive: local.Launch.Task == ""}
	kept, err := session.Keep(ctx, end, func(k session.Kept) (err error) {
		if k == session.KeptFiles {
			local, err = p.captureFiles(ctx, local, r, pod)
		} else {
			local, err = p.capture(ctx, local, r, pod)
		}
		return err
	}, func(next session.Kept, err error) {
		p.logf("Discarded the captured state of stopped visit %s of execution %s and kept the %s: %v",
			local.Launch.AllocationID, local.Launch.ExecutionID, next, err)
		local.Exited = local.Exited.CouldNotSave()
	})
	if err != nil {
		return local, err
	}
	switch kept {
	case session.KeptInput:
		return p.keepInput(local, r)
	case session.KeptWorkspace:
		return p.retain(local, r, kept, "")
	}
	return local, nil
}

// keepWithoutHelper retains what a fenced visit keeps once its checkpoint
// helper has ended, which nothing restarts. The visit keeps what it started from and
// its exit says so (Exit.Unsaved). A task that had no turn had nothing to lose.
func (p *Placement) keepWithoutHelper(local retained, r registry.Record) (retained, error) {
	if local.OutputDigest != "" || local.Turnless && local.Launch.Task != "" {
		return local, nil
	}
	local.Exited = local.Exited.Unsaved()
	if local.fresh() {
		return p.retain(local, r, session.KeptWorkspace, "")
	}
	return p.keepInput(local, r)
}

// keepInput makes the checkpoint a resumed visit started from its output:
// nothing the visit did is kept.
func (p *Placement) keepInput(local retained, r registry.Record) (retained, error) {
	if local.OutputDigest != "" {
		return local, nil
	}
	l := local.Launch
	data, err := p.readArtifact(l.AllocationID, "input")
	if err != nil {
		return local, err
	}
	meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
	if err != nil || meta.SHA256 != l.CheckpointDigest || meta.Harness != l.Harness || meta.ThreadID != l.ThreadID {
		return local, errors.New("placement: retained input checkpoint invalid")
	}
	if err = p.atomic(p.artifactPath(l.AllocationID, "output"), data); err != nil {
		return local, err
	}
	return p.retain(local, r, session.KeptInput, meta.SHA256)
}

func (p *Placement) stopped(local retained, r registry.Record) (session.Stopped, error) {
	if !local.WriterFenced || r.Receipt == nil || local.OutputDigest != r.Receipt.CheckpointDigest {
		return session.Stopped{}, errors.New("placement: trusted checkpoint receipt unavailable")
	}
	usage := make(map[string]budget.TrustedUsage, len(r.Receipt.Seals))
	for name, value := range r.Receipt.Seals {
		usage[string(name)] = value
	}
	i := inc(r)
	s := session.Stopped{Launch: local.Launch, Incarnation: i, ActualStopped: true, ThreadID: local.thread(r), Receipt: &session.Receipt{Launch: local.Launch, Incarnation: i, Usage: usage}, Exit: local.Exited}
	// The registry keeps a receipt with no checkpoint only for a first visit:
	// a turnless one, with no thread, or one whose harness exited without
	// proving its conversation, which reports that thread with its exit, as
	// the Docker placement does. Neither has anything to return.
	if r.Receipt.CheckpointDigest == "" {
		if s.ThreadID != "" && local.Exited == nil {
			return session.Stopped{}, errors.New("placement: stop without a checkpoint names a native thread")
		}
		if local.FilesDigest == "" {
			return s, nil
		}
		files, err := p.readArtifact(local.Launch.AllocationID, "files")
		if err == nil && fmt.Sprintf("%x", sha256.Sum256(files)) != local.FilesDigest {
			err = errors.New("placement: retained files changed")
		}
		s.Workspace = files
		return s, err
	}
	data, err := p.readArtifact(local.Launch.AllocationID, "output")
	if err != nil {
		return session.Stopped{}, err
	}
	meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
	if err != nil || meta.SHA256 != local.OutputDigest || meta.Harness != local.Launch.Harness || meta.ThreadID != local.thread(r) {
		return session.Stopped{}, errors.New("placement: retained checkpoint invalid")
	}
	s.Checkpoint, s.CheckpointDigest = data, local.OutputDigest
	return s, nil
}
func (p *Placement) physicalFence(ctx context.Context, local *retained, r registry.Record) (bool, error) {
	if r.RunUID == "" {
		return false, errors.New("placement: worker incarnation unavailable")
	}
	pod, err := p.exactPod(ctx, r)
	if apierrors.IsNotFound(err) {
		return local.WriterFenced, nil
	}
	if err != nil {
		return false, err
	}
	if !sandboxpod.Observe(pod).Agent.Ended() {
		return false, nil
	}
	if !local.WriterFenced {
		local.WriterFenced = true
		if err = p.save(*local, &r); err != nil {
			local.WriterFenced = false
			return false, err
		}
	}
	return true, nil
}

func (p *Placement) releaseWriterFence(ctx context.Context, local retained, r registry.Record) error {
	if !local.WriterFenced {
		return errWriterFenceUnknown
	}
	pod, err := p.exactPod(ctx, r)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if seen := sandboxpod.Observe(pod); !seen.Agent.Ended() && !seen.NeverRan() {
		return errors.New("placement: exact writer is not terminated")
	}
	if !slices.Contains(pod.Finalizers, runtimekube.ManagedWriterFenceFinalizer) {
		return nil
	}
	original := pod.DeepCopy()
	pod.Finalizers = slices.DeleteFunc(pod.Finalizers, func(value string) bool { return value == runtimekube.ManagedWriterFenceFinalizer })
	return p.config.Kube.Patch(ctx, pod, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func (p *Placement) finishStopped(ctx context.Context, local retained, r registry.Record) error {
	pod, err := p.exactPod(ctx, r)
	if apierrors.IsNotFound(err) && local.WriterFenced {
		return nil
	}
	if err != nil {
		return err
	}
	if sandboxpod.Observe(pod).Capture.Running {
		if err = p.finish(ctx, local, r, pod); err != nil {
			return err
		}
	}
	return p.releaseWriterFence(ctx, local, r)
}

// finish ends the capture helper of pod, the Pod of the stopped
// registration r, once local retains its fence, checkpoint and receipt: the
// last fixed command of a stop. The helper is its container's main process,
// so its own end can cut the exec that carries finish's exit status, and the
// acknowledgement is lost although the finish happened. A failed finish is
// therefore done when a fresh read proves it (helperFinished); otherwise it
// fails as before, and the stop stays unproven (ADR 0068).
func (p *Placement) finish(ctx context.Context, local retained, r registry.Record, pod *corev1.Pod) error {
	_, err := p.control(ctx, pod, runtimekube.CaptureContainer, []string{helperPath, helperFinish}, nil, 64<<10)
	if err == nil {
		return nil
	}
	proof, ok := p.helperFinished(ctx, local, r)
	if !ok {
		return err
	}
	p.logf("Treated the finish of the checkpoint helper in Pod %s/%s as done, because %s: %v", pod.Namespace, pod.Name, proof, err)
	return nil
}

// helperFinished reports what proves that the capture helper of r's exact
// Pod has finished, and whether anything does. The registration must be
// stopped with its receipt and local's writer fenced, which that receipt
// proves (ADR 0066). Then it reads the Pod afresh, every 100 milliseconds
// for at most p.helperEndWait, since the kubelet reports a container's end
// only at its next relist, until either the Pod is gone, so no helper is
// left to finish, as the replay of a stopped visit takes it (finishStopped),
// or the reading proves the finish (finishReading). A reading that can no
// longer become proof (a helper ended with another code, a replaced Pod)
// ends the wait at once. A helper still running when the wait ends, a
// termination the runtime did not report for that container, or reads that
// fail prove nothing.
func (p *Placement) helperFinished(ctx context.Context, local retained, r registry.Record) (string, bool) {
	if r.Phase != registry.Stopped || r.Receipt == nil || !local.WriterFenced {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, p.helperEndWait)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		pod, err := p.exactPod(ctx, r)
		var rejection *profile.Rejection
		switch {
		case apierrors.IsNotFound(err):
			return "the Pod is gone", true
		case errors.As(err, &rejection):
			return "", false
		case err == nil:
			proven, final := finishReading(pod)
			if proven {
				return "the helper ended with code 0", true
			}
			if final {
				return "", false
			}
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-ticker.C:
		}
	}
}

// finishReading reports whether one reading of a stopped visit's Pod proves
// that its capture helper finished, and whether the reading is final: it can
// never become proof. The helper's container ended, by the runtime's own
// report, with code 0, which the helper returns only from a finish it
// acknowledged: its deadline, SIGTERM and every error exit 1, and the Pod
// never restarts a container. Ended with another code is final.
func finishReading(pod *corev1.Pod) (proven, final bool) {
	helper := sandboxpod.Observe(pod).Capture
	if !helper.Ended() {
		return false, false
	}
	return helper.Terminated.ExitCode == 0, true
}
func (p *Placement) exactPod(ctx context.Context, r registry.Record) (*corev1.Pod, error) {
	var pod corev1.Pod
	if err := p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.AgentNamespace, Name: runtimekube.RunName(types.UID(r.RunUID))}, &pod); err != nil {
		return nil, err
	}
	if string(pod.UID) != r.PodUID || pod.Labels[runtimekube.RunUIDLabel] != r.RunUID || pod.Labels[runtimekube.RunNamespaceLabel] != p.config.Namespace {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	return &pod, nil
}
func (p *Placement) Abort(ctx context.Context, l session.Launch, i session.Incarnation) (session.Observation, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Observation{}, err
	}
	defer unlock()
	local, r, err := p.settling(ctx, l)
	if err != nil {
		return session.Observation{}, err
	}
	if inc(r) != i {
		return session.Observation{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if r.Phase == registry.Stopped {
		fenced, err := p.physicalFence(ctx, &local, r)
		if err != nil || !fenced {
			return session.Observation{}, errors.Join(err, errWriterFenceUnknown)
		}
		if err = p.finishStopped(ctx, local, r); err != nil {
			return session.Observation{}, err
		}
		stopped, err := p.stopped(local, r)
		return session.Observation{Launch: l, Incarnation: i, State: session.PlacementStopped, Stopped: &stopped}, err
	}
	r, err = p.registry.Cancel(ctx, r.Reference)
	if err != nil {
		return session.Observation{}, semantic(err)
	}
	var run api.AgentRun
	if err = p.config.Kube.Get(ctx, client.ObjectKey{Namespace: p.config.Namespace, Name: r.IntendedRunName}, &run); err == nil {
		if string(run.UID) != r.RunUID {
			return session.Observation{}, &profile.Rejection{Code: profile.CodeConflict}
		}
		original := run.DeepCopy()
		run.Spec.Cancel = true
		if err = p.config.Kube.Patch(ctx, &run, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return session.Observation{}, err
		}
	} else if !apierrors.IsNotFound(err) {
		return session.Observation{}, err
	}
	o := session.Observation{Launch: l, Incarnation: i, State: session.PlacementUnknown}
	if r, err = p.fenceCancelled(ctx, &local, r); err != nil {
		return o, err
	}
	stopped := cancelledStopped(local, r)
	o.State, o.Stopped = session.PlacementStopped, &stopped
	return o, nil
}

// fenceCancelledWait bounds fenceCancelled's wait for the agent container of
// a deleted Pod to be seen to stop. It covers the Pod's default termination
// grace of 30 seconds and the seal, and stays under the home's 2-minute wait
// for an abort (abortWait in profile), so a remote caller receives the
// executor's answer. A container never seen to stop, as on a lost node,
// whose Pod the writer-fence finalizer keeps, would otherwise hold the
// cancellation, and a caller with no deadline such as the executor's
// driver, for ever: past the bound the fence is reported unknown, the
// coordinator records unknown-stop and a recover waits again.
const fenceCancelledWait = 90 * time.Second

// fenceCancelled forcibly stops the exact Pod bound to a cancelled
// registration and returns once its writer is fenced: its native container
// was observed terminated, or never ran. It then seals the
// usage when it can and releases the writer-fence finalizer. A Pod gone
// without retained fence evidence stays unknown (ADR 0010).
func (p *Placement) fenceCancelled(ctx context.Context, local *retained, r registry.Record) (registry.Record, error) {
	// The exact Pod is deleted with a UID precondition. A replacement at the same
	// name is never killed or accepted as proof about this incarnation.
	pod, err := p.exactPod(ctx, r)
	if err == nil {
		uid := pod.UID
		if err = p.config.Kube.Delete(ctx, pod, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return r, err
		}
	} else if !apierrors.IsNotFound(err) {
		return r, err
	} else if !local.WriterFenced {
		return r, errors.New("placement: absent Pod has no retained writer fence")
	}
	ctx, cancel := context.WithTimeout(ctx, p.fenceWait)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		fenced, err := p.physicalFence(ctx, local, r)
		if err == nil && !fenced {
			fenced, err = p.neverRanFence(ctx, local, r)
		}
		if err != nil {
			return r, err
		}
		if fenced {
			if r.Receipt == nil {
				// Never initialize an absent account during cancellation. Failed or
				// incomplete seals leave usage unknown despite a known writer fence.
				if sealed, err := p.sealCancellation(ctx, r); err == nil {
					r = sealed
				}
			}
			return r, p.releaseWriterFence(ctx, *local, r)
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("%w: Pod %s/%s of AgentRun %s was deleted but its agent container has not been seen to stop: %w",
				errWriterFenceUnknown, p.config.AgentNamespace, runtimekube.RunName(types.UID(r.RunUID)), r.IntendedRunName, ctx.Err())
		case <-ticker.C:
		}
	}
}

// neverRanFence records the fence of an exact Pod that is being deleted and
// whose agent container never ran (sandboxpod.Observation.NeverRan).
func (p *Placement) neverRanFence(ctx context.Context, local *retained, r registry.Record) (bool, error) {
	pod, err := p.exactPod(ctx, r)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil || !sandboxpod.Observe(pod).NeverRan() {
		return false, err
	}
	if !local.WriterFenced {
		local.WriterFenced = true
		if err = p.save(*local, &r); err != nil {
			local.WriterFenced = false
			return false, err
		}
	}
	return true, nil
}

func (p *Placement) sealCancellation(ctx context.Context, r registry.Record) (registry.Record, error) {
	seals := make(map[api.CapabilityKind]budget.TrustedUsage, len(r.Ceilings))
	for name := range r.Ceilings {
		seal, err := p.ledger.Seal(ctx, account(r, name))
		if err != nil {
			return r, err
		}
		seals[name] = seal
	}
	sealed, err := p.registry.CompleteCancel(ctx, r.Reference, seals)
	return sealed, semantic(err)
}

// Called only after independently observing the exact writer fence. A nil
// registry receipt is explicit unknown usage; it is never synthesized as zero.
func cancelledStopped(local retained, r registry.Record) session.Stopped {
	l, i := local.Launch, inc(r)
	s := session.Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: local.thread(r)}
	if r.Receipt != nil {
		usage := make(map[string]budget.TrustedUsage, len(r.Receipt.Seals))
		for name, value := range r.Receipt.Seals {
			usage[string(name)] = value
		}
		s.Receipt = &session.Receipt{Launch: l, Incarnation: i, Usage: usage}
	}
	return s
}

func (p *Placement) Attach(ctx context.Context, l session.Launch, i session.Incarnation, input io.Reader, output io.Writer) error {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return err
	}
	local, r, err := p.retained(ctx, l)
	unlock()
	if err != nil {
		return err
	}
	if inc(r) != i || r.Phase != registry.Active {
		return &profile.Rejection{Code: profile.CodeConflict}
	}
	// Check the retained launch the way stop and inspect do: a first visit
	// from a workspace has no conversation ID or checkpoint yet.
	live := func(ctx context.Context) error {
		_, err := p.liveProfileInput(ctx, local.Launch, local.fresh())
		return err
	}
	if err = live(ctx); err != nil {
		return err
	}
	pod, err := p.activePod(ctx, r)
	if err != nil {
		return err
	}
	if seen := sandboxpod.Observe(pod); !seen.Agent.Running || seen.Deleting {
		return &profile.Rejection{Code: profile.CodeConflict}
	}
	ctx, cancel := deadline.At(l.Deadline).Context(ctx)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				current, err := p.registry.Get(ctx, r.Reference)
				if err != nil || current.Phase != registry.Active || inc(current) != i {
					cancel()
					return
				}
				if err = live(ctx); err != nil {
					cancel()
					return
				}
				currentPod, err := p.activePod(ctx, current)
				if err != nil || !sandboxpod.Observe(currentPod).Agent.Running || sandboxpod.Observe(currentPod).Deleting {
					cancel()
					return
				}
			}
		}
	}()
	return p.exec.Execute(ctx, pod.Namespace, pod.Name, nativeContainer, []string{nativePath, string(harness.NativeAttach)}, input, output, &boundedio.Buffer{Max: 16 << 10, Truncate: true})
}
