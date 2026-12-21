package placement

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	runtimekube "github.com/andrewmccall/sproozi/internal/runtime/kubernetes"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/sandboxpod"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const fixtureNamespace = "runs"
const fixtureInstruction = "Approved immutable instructions"
const fixtureThread = "01a126e8-288d-7350-9b52-627e16048343"
const fixtureMax = int64(8 << 20)
const fixtureRuntimeName = "native"
const fixtureTypeKey = "type"

// fixtureWorker is the run's ServiceAccount the controller records.
const fixtureWorker = "approved-worker"

// fixtureTemplate is the managed template the fixtures register against.
const fixtureTemplate = "approved"
const fixturePolicy = "policy"

// containerStatusUnknown is the kubelet's reason for a termination it made
// up for a container it could no longer find.
const containerStatusUnknown = "ContainerStatusUnknown"

// unknownTerminationMessage is the kubelet's message for that termination.
const unknownTerminationMessage = "The container could not be located when the pod was terminated"

func fixtureTermination(containerID string, exitCode int32) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ContainerID: containerID, ExitCode: exitCode, FinishedAt: metav1.Now(), Reason: "Completed",
	}}
}

func TestWriterFenceRejectsSyntheticUnknownContainerTermination(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	local, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	// Literal kubelet v1.33.1 unknown-runtime shape: the outer container ID is
	// retained, but synthetic termination carries no runtime ID or finish time.
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 137, Reason: "ContainerStatusUnknown",
		Message: unknownTerminationMessage,
	}}
	if err = kube.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if fenced, err := p.physicalFence(t.Context(), &local, r); err != nil || fenced || local.WriterFenced {
		t.Fatalf("synthetic termination became runtime fence: %v %v", fenced, err)
	}
	kube.deferTermination = true
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	o, err := p.Abort(ctx, l, i)
	if err == nil || o.State == session.PlacementStopped || o.Stopped != nil {
		t.Fatalf("synthetic termination supplied cancellation refund: %+v %v", o, err)
	}
	local, r, err = p.retained(t.Context(), l)
	if err != nil || local.WriterFenced || r.Receipt != nil {
		t.Fatalf("synthetic termination retained stop or usage: %+v %+v %v", local, r, err)
	}
	if _, err = p.ledger.Reserve(t.Context(), account(r, api.CapabilityModelInference), budget.UsageReservation{
		RequireExisting: true, MaxUnits: 100, MaxCostMicros: 1000, Units: 1, CostMicros: 1,
	}); err != nil {
		t.Fatalf("synthetic termination sealed the uncertain account: %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*corev1.ContainerStateTerminated)
		want   bool
	}{
		{"real-completion", func(*corev1.ContainerStateTerminated) {}, true},
		{"unknown-with-fields", func(s *corev1.ContainerStateTerminated) { s.Reason = containerStatusUnknown }, false},
		{"missing-finish", func(s *corev1.ContainerStateTerminated) { s.FinishedAt = metav1.Time{} }, false},
		{"different-runtime", func(s *corev1.ContainerStateTerminated) { s.ContainerID = "containerd://replacement" }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := pod.DeepCopy()
			candidate.Status.ContainerStatuses[0].State = fixtureTermination(candidate.Status.ContainerStatuses[0].ContainerID, 0)
			test.mutate(candidate.Status.ContainerStatuses[0].State.Terminated)
			if got := sandboxpod.Observe(candidate).Agent.Ended(); got != test.want {
				t.Fatalf("writer termination=%v, want %v", got, test.want)
			}
		})
	}
}

// admissionClient models an ordinary controller publishing an admitted Pod. It
// does not replace live controller/CNI/helper proof: command execution below is
// deliberately a retained protocol fixture.
type admissionClient struct {
	client.Client
	runCreates       int
	deferTermination bool
	// queued leaves a created run Queued with no Pod, as a run waiting
	// under a concurrency cap is.
	queued bool
	// workspaceBytes, when set, is the size limit of the Pod's workspace volume.
	workspaceBytes int64
	// reconcile, when set, runs after each patch of a run, as the
	// controller's next reconcile would.
	reconcile func(context.Context, *api.AgentRun)
	// patchErr fails the next patch once, as a crash before it would.
	patchErr error
	// podRead, when set, changes each Pod a Get reads, as a Pod the
	// kubelet or a deletion changed between reads would read.
	podRead atomic.Pointer[func(*corev1.Pod)]
	// runRead, when set, is called with each AgentRun a Get reads, so a
	// test can count the reads of a wait.
	runRead atomic.Pointer[func(*api.AgentRun)]
	// getErr, when set, is called with each object a Get is about to read,
	// and a non-nil result fails that Get, as an API server that cannot
	// answer does.
	getErr atomic.Pointer[func(client.Object) error]
}

func (c *admissionClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
	if fail := c.getErr.Load(); fail != nil {
		if err := (*fail)(obj); err != nil {
			return err
		}
	}
	if err := c.Client.Get(ctx, key, obj, options...); err != nil {
		return err
	}
	if pod, ok := obj.(*corev1.Pod); ok {
		if read := c.podRead.Load(); read != nil {
			(*read)(pod)
		}
	}
	if run, ok := obj.(*api.AgentRun); ok {
		if read := c.runRead.Load(); read != nil {
			(*read)(run)
		}
	}
	return nil
}

func (c *admissionClient) Create(ctx context.Context, obj client.Object, options ...client.CreateOption) error {
	if obj.GetUID() == "" {
		obj.SetUID(types.UID(uuid.NewString()))
	}
	run, ok := obj.(*api.AgentRun)
	if !ok {
		return c.Client.Create(ctx, obj, options...)
	}
	c.runCreates++
	if c.queued {
		if err := c.Client.Create(ctx, run, options...); err != nil {
			return err
		}
		run.Status.Phase = api.AgentRunPhaseQueued
		return c.Client.Status().Update(ctx, run)
	}
	run.Status.Phase = api.AgentRunPhaseRunning
	run.Status.Identity = api.AgentRunIdentity{SandboxName: runtimekube.RunName(run.UID), ServiceAccountName: fixtureWorker}
	if err := c.Client.Create(ctx, run, options...); err != nil {
		return err
	}
	pod := admittedPod(run)
	if c.workspaceBytes > 0 {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: resource.NewQuantity(c.workspaceBytes, resource.BinarySI)}}})
	}
	return c.Client.Create(ctx, pod)
}

// admittedPod is the running managed worker Pod the controller would create
// for run: writer-fence finalizer, Run labels, and both the native container
// and the capture helper running.
func admittedPod(run *api.AgentRun) *corev1.Pod {
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  runtimekube.AgentsNamespace,
			Name:       run.Status.Identity.SandboxName,
			UID:        types.UID(uuid.NewString()),
			Finalizers: []string{runtimekube.ManagedWriterFenceFinalizer},
			Labels: map[string]string{
				runtimekube.ManagedByLabel:    runtimekube.ManagedByValue,
				runtimekube.RunUIDLabel:       string(run.UID),
				runtimekube.RunNamespaceLabel: run.Namespace,
			},
		},
		Spec: corev1.PodSpec{ServiceAccountName: fixtureWorker},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: nativeContainer, ContainerID: "containerd://native", State: running},
				{Name: runtimekube.CaptureContainer, ContainerID: "containerd://helper", State: running},
			},
		},
	}
}

// The API finalizer retains the object; this separate fixture observation models
// the kubelet reporting actual termination, not deletion itself proving a stop.
func (c *admissionClient) Delete(ctx context.Context, obj client.Object, options ...client.DeleteOption) error {
	if err := c.Client.Delete(ctx, obj, options...); err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || c.deferTermination {
		return nil
	}
	var current corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), &current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	for index := range current.Status.ContainerStatuses {
		current.Status.ContainerStatuses[index].State = fixtureTermination(current.Status.ContainerStatuses[index].ContainerID, 137)
	}
	current.Status.Phase = corev1.PodFailed
	return c.Client.Status().Update(ctx, &current)
}

// olderCapture is how a helper before 0.4.0 saved a visit.
const olderCapture = "capture-stopped"

type protocolExecutor struct {
	// helperCaptures, when set, answers the checkpoint helper's captures.
	helperCaptures func(ctx context.Context, args []string) ([]byte, error)
	// olderHelper makes the checkpoint helper one from before 0.4.0.
	olderHelper                bool
	kube                       client.Client
	data                       []byte
	meta                       checkpoint.Metadata
	initial                    []byte
	state                      harness.NativeState
	lostActivate, skipActivate bool
	finishes                   int
	onCommand                  func(string) error
	failQuiesce                bool
	lostQuiesce                bool
	// moved is the conversation the supervisor reports instead of the
	// launch's, as after /clear.
	moved string
	// turnless makes the supervisor report a first visit with no native
	// conversation once input is gated (ADR 0032).
	turnless bool
	// dialog is what an active supervisor says a stop would wait for.
	dialog string
	// status, when set, is the supervisor's whole answer to status, as an earlier
	// image's gives it.
	status *harness.NativeReply
	// pendingQuiesce makes the supervisor answer a quiesce with a turn
	// still running: input stays gated and the harness keeps running.
	pendingQuiesce bool
	// captureErr makes the capture helper fail; captureFailures makes it
	// fail that many times first. captureInvalid makes it return bytes that
	// are not a checkpoint, as a captured state that does not validate.
	captureErr      error
	captureFailures int
	// captureExit makes the capture helper end with that code.
	captureExit    int
	captureInvalid bool
	captures       int
	captureArgs    []string
	// finishOutcome, when set, carries out finish in place of the helper
	// ending with code 0 and the exec reporting success: it changes the Pod
	// as the helper's end would and returns what the exec reports.
	finishOutcome func(ctx context.Context, namespace, pod string) error
	// logs is the native container's output, where the supervisor writes
	// its exit report.
	logs []byte
	// logsErr makes reading the native container's output fail.
	logsErr error
	// remote is the supervisor's answer to a remote-control operation.
	remote *harness.RemoteStatus
}

func (e *protocolExecutor) Logs(_ context.Context, _, _, container string) ([]byte, error) {
	if container != nativeContainer {
		return nil, errors.New("unexpected container logs")
	}
	if e.logsErr != nil {
		return nil, e.logsErr
	}
	return e.logs, nil
}

func (e *protocolExecutor) Execute(ctx context.Context, namespace, pod, container string, args []string, input io.Reader, output, _ io.Writer) error {
	// The question of the helper's release changes nothing, so the order of what a
	// stop does leaves it out.
	if e.onCommand != nil && args[1] != checkpoint.VersionCommand {
		if err := e.onCommand(args[1]); err != nil {
			return err
		}
	}
	if container == runtimekube.CaptureContainer {
		if handled, err := e.helper(ctx, namespace, pod, args, input, output); handled {
			return err
		}
	}
	return e.supervisor(ctx, namespace, pod, args, output)
}

// helper answers the fixed capture helper's commands, and reports false for
// any other command.
func (e *protocolExecutor) helper(ctx context.Context, namespace, pod string, args []string, input io.Reader, output io.Writer) (bool, error) {
	switch args[1] {
	case checkpoint.PrepareCommand:
		data, err := io.ReadAll(input)
		if err == nil && !bytes.Equal(data, e.data) && !bytes.Equal(data, e.initial) {
			err = errors.New("invalid input")
		}
		if err != nil {
			return true, err
		}
		meta, err := checkpoint.Inspect(data, fixtureMax)
		if err != nil {
			return true, err
		}
		return true, json.NewEncoder(output).Encode(checkpoint.Acknowledgement{Harness: harness.NativeKind(args[3]),
			ThreadID: meta.ThreadID, SHA256: meta.SHA256})
	case checkpoint.VersionCommand:
		// A helper that the test answers for says itself whether it is an earlier one.
		older := e.olderHelper
		if e.helperCaptures != nil {
			_, err := e.helperCaptures(ctx, args[1:])
			older = older || errors.Is(err, exitStatus(1))
		}
		if older {
			return true, exitStatus(1)
		}
		_, err := io.WriteString(output, strconv.Itoa(checkpoint.FormatVersion)+"\n")
		return true, err
	case checkpoint.CheckCommand:
		if e.dialog == "" {
			return true, json.NewEncoder(output).Encode(workspace.Omissions{})
		}
		return true, json.NewEncoder(output).Encode(workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: ".git", Reason: "an unfinished merge"}}})
	case checkpoint.CaptureCommand, olderCapture:
		e.captureArgs = append([]string(nil), args...)
		e.captures++
		data, err := e.data, error(nil)
		switch {
		case e.helperCaptures != nil:
			data, err = e.helperCaptures(ctx, args[1:])
		case e.captureErr != nil:
			err = e.captureErr
		case e.captureFailures > 0:
			e.captureFailures--
			err = errors.New("capture helper failed")
		case e.captureInvalid:
			err = exitStatus(checkpoint.ExitStateRefused)
		case e.captureExit != 0:
			err = exitStatus(e.captureExit)
		}
		if err != nil {
			return true, err
		}
		_, err = output.Write(data)
		return true, err
	case helperFinish:
		e.finishes++
		if e.finishOutcome != nil {
			return true, e.finishOutcome(ctx, namespace, pod)
		}
		var actual corev1.Pod
		if err := e.kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: pod}, &actual); err != nil {
			return true, err
		}
		actual.Status.ContainerStatuses[1].State = fixtureTermination(actual.Status.ContainerStatuses[1].ContainerID, 0)
		return true, e.kube.Status().Update(ctx, &actual)
	}
	return false, nil
}

// supervisor answers the native supervisor's commands.
func (e *protocolExecutor) supervisor(ctx context.Context, namespace, pod string, args []string, output io.Writer) error {
	switch args[1] {
	case string(harness.NativeActivate):
		if !e.skipActivate {
			e.state = harness.NativeActive
		}
		if e.lostActivate {
			e.lostActivate = false
			return errors.New("lost native acknowledgement")
		}
	case string(harness.NativeGate):
		e.state = harness.NativeStopping
	case string(harness.NativeQuiesce):
		if e.failQuiesce {
			return errors.New("native completed turn remains unavailable")
		}
		if e.pendingQuiesce {
			return json.NewEncoder(output).Encode(harness.NativeReply{Op: harness.NativeQuiesce, State: e.state,
				ThreadID: fixtureThread, Waiting: "the native turn to complete"})
		}
		e.state = harness.NativeStopped
		var actual corev1.Pod
		if err := e.kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: pod}, &actual); err != nil {
			return err
		}
		actual.Status.ContainerStatuses[0].State = fixtureTermination(actual.Status.ContainerStatuses[0].ContainerID, 0)
		if err := e.kube.Status().Update(ctx, &actual); err != nil {
			return err
		}
		if e.lostQuiesce {
			return errors.New("lost completed-turn acknowledgement")
		}
	case string(harness.NativeRemoteOn), string(harness.NativeRemoteOff):
		return json.NewEncoder(output).Encode(harness.NativeReply{Op: harness.NativeOp(args[1]), State: e.state,
			Remote: e.remote})
	case string(harness.NativeStatus):
		if e.status != nil {
			return json.NewEncoder(output).Encode(e.status)
		}
		if e.dialog != "" {
			return json.NewEncoder(output).Encode(harness.NativeReply{Op: harness.NativeStatus, State: e.state,
				ThreadID: fixtureThread, Waiting: e.dialog})
		}
	default:
		return errors.New("unexpected command")
	}
	if e.turnless {
		reply := map[string]any{"op": args[1], "state": e.state}
		if e.state == harness.NativeActive {
			reply["completion"] = harness.NativeCompletion{Observation: harness.NativeSavesAlways}
		} else if e.state != harness.NativePrepared {
			reply["turnless"] = true
		}
		return json.NewEncoder(output).Encode(reply)
	}
	thread := cmp.Or(e.moved, fixtureThread)
	if e.initial != nil && (e.state == harness.NativePrepared || args[1] == string(harness.NativeActivate)) {
		thread = ""
	}
	return json.NewEncoder(output).Encode(map[string]any{"op": args[1], "state": e.state, "threadId": thread})
}

type observedLedger struct {
	budget.Ledger
	beforeSeal func(context.Context, budget.AccountKey) error
}

func (l *observedLedger) Seal(ctx context.Context, key budget.AccountKey) (budget.TrustedUsage, error) {
	if err := l.beforeSeal(ctx, key); err != nil {
		return budget.TrustedUsage{}, err
	}
	return l.Ledger.Seal(ctx, key)
}

func TestMoveStopWaitsForNativeTurnBeforeGatewayRevocationAndSeal(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(ctx, l, i); err != nil {
		t.Fatal(err)
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	e.onCommand = func(command string) error {
		if command == string(harness.NativeGate) || command == string(harness.NativeQuiesce) {
			r, err := p.registry.Get(ctx, local.Reference)
			if err != nil {
				return err
			}
			if r.Phase != registry.Active {
				return errors.New("gateway revoked before native completed turn")
			}
			var run api.AgentRun
			if err = kube.Get(ctx, client.ObjectKey{Namespace: fixtureNamespace, Name: runName(l)}, &run); err != nil {
				return err
			}
			if err = registry.RequireActive(ctx, kube, &run, &r, runtimekube.AgentsNamespace); err != nil {
				return err
			}
			reservation, err := p.ledger.Reserve(ctx, account(r, api.CapabilityModelInference), budget.UsageReservation{RequireExisting: true, MaxUnits: 100, MaxCostMicros: 1000, Units: 1, CostMicros: 1})
			if err != nil {
				return err
			}
			if err = p.ledger.Settle(ctx, reservation, budget.TrustedUsage{Units: 1, CostMicros: 1}); err != nil {
				return err
			}
		}
		events = append(events, command)
		return nil
	}
	p.ledger = &observedLedger{Ledger: p.ledger, beforeSeal: func(ctx context.Context, _ budget.AccountKey) error {
		r, err := p.registry.Get(ctx, local.Reference)
		if err != nil {
			return err
		}
		if r.Phase != registry.Stopping {
			return errors.New("seal preceded gateway revocation")
		}
		retained, err := p.load(l)
		if err != nil {
			return err
		}
		if !retained.NativeQuiet {
			return errors.New("quiet handoff was not durably saved")
		}
		pod, err := p.exactPod(ctx, r)
		if err != nil {
			return err
		}
		if !sandboxpod.Observe(pod).Agent.Ended() {
			return errors.New("seal preceded actual writer stop")
		}
		events = append(events, "seal")
		return nil
	}}
	s, err := p.Stop(ctx, l, i)
	if err != nil {
		t.Fatal(err)
	}
	want := "gate status quiesce seal capture finish"
	if strings.Join(events, " ") != want || s.Receipt.Usage["model.inference"].Units != 2 {
		t.Fatalf("stop order/turn usage: %v %+v", events, s.Receipt)
	}
}

// A person who moved to another conversation, as with /clear, is kept there:
// the stop of a resumed visit names the thread its own supervisor reported,
// and only a checkpoint of that thread is accepted.
func TestStopOfAResumedVisitKeepsTheConversationItMovedTo(t *testing.T) {
	t.Parallel()
	const moved = "87654321-4321-4321-4321-cba987654321"
	for name, thread := range map[string]string{"checkpoint of that conversation": moved, "checkpoint of the launch's": fixtureThread} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _, e, l, data := setup(t)
			i, err := p.Prepare(t.Context(), l, data)
			if err != nil {
				t.Fatal(err)
			}
			if err = p.Activate(t.Context(), l, i); err != nil {
				t.Fatal(err)
			}
			e.moved = moved
			e.data, e.meta = buildFixtureArtifactKind(t, harness.NativeCodex, "moved", thread)
			stopped, err := p.Stop(t.Context(), l, i)
			if thread != moved {
				// The visit's work is still in its Pod, and a repeated stop saves it.
				if err == nil {
					t.Fatalf("a checkpoint of another conversation was taken for it: thread %s exit %+v", stopped.ThreadID, stopped.Exit)
				}
				e.data, e.meta = buildFixtureArtifactKind(t, harness.NativeCodex, "moved", moved)
				stopped, err = p.Stop(t.Context(), l, i)
			}
			if err != nil || stopped.ThreadID != moved || stopped.CheckpointDigest != e.meta.SHA256 ||
				!session.SameLaunch(stopped.Launch, l) {
				t.Fatalf("stop: thread %s checkpoint %s, %v", stopped.ThreadID, stopped.CheckpointDigest, err)
			}
			replay, err := p.Stop(t.Context(), l, i)
			if err != nil || replay.ThreadID != moved || replay.CheckpointDigest != stopped.CheckpointDigest {
				t.Fatalf("replay: thread %s, %v", replay.ThreadID, err)
			}
		})
	}
}

func TestUnknownNativeQuiescenceKeepsGatewayAndAllocationUntilRetry(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(ctx, l, i); err != nil {
		t.Fatal(err)
	}
	e.failQuiesce = true
	sealed := 0
	p.ledger = &observedLedger{Ledger: p.ledger, beforeSeal: func(context.Context, budget.AccountKey) error { sealed++; return nil }}
	if _, err = p.Stop(ctx, l, i); err == nil {
		t.Fatal("unknown quiescence was accepted")
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.registry.Get(ctx, local.Reference)
	if err != nil {
		t.Fatal(err)
	}
	if r.Phase != registry.Active || local.NativeQuiet || r.Receipt != nil || local.OutputDigest != "" || sealed != 0 {
		t.Fatalf("unknown turn freed/revoked allocation: %+v %+v seals=%d", r, local, sealed)
	}
	e.failQuiesce = false
	if _, err = p.Stop(ctx, l, i); err != nil || sealed != 1 {
		t.Fatalf("completed turn retry: %v seals=%d", err, sealed)
	}
}

// A failed seal after the exact Pod terminated is the Placement.Stop
// "fenced, usage unsealed" outcome, the same as Docker's, not an unknown stop.
func TestSealFailureAfterFenceReportsStoppedWriterWithUnsealedUsage(t *testing.T) {
	t.Parallel()
	p, _, _, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(ctx, l, i); err != nil {
		t.Fatal(err)
	}
	ledgerDown := true
	p.ledger = &observedLedger{Ledger: p.ledger, beforeSeal: func(context.Context, budget.AccountKey) error {
		if ledgerDown {
			return errors.New("ledger unavailable")
		}
		return nil
	}}
	stopped, err := p.Stop(ctx, l, i)
	if !errors.Is(err, session.ErrUsageUnsealed) {
		t.Fatalf("seal failure error = %v, want ErrUsageUnsealed", err)
	}
	if !stopped.ActualStopped || stopped.Receipt != nil || stopped.Incarnation != i {
		t.Fatalf("seal failure result = %+v, want fenced writer without receipt", stopped)
	}
	ledgerDown = false
	if stopped, err = p.Stop(ctx, l, i); err != nil || stopped.Receipt == nil {
		t.Fatalf("retried stop did not seal: %+v %v", stopped, err)
	}
}

func TestRevokedStoppingRetryNeedsPositiveNativeQuietObservation(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(ctx, l, i); err != nil {
		t.Fatal(err)
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.registry.Stop(ctx, local.Reference); err != nil {
		t.Fatal(err)
	}
	var commands []string
	e.onCommand = func(command string) error { commands = append(commands, command); return nil }
	if _, err = p.Stop(ctx, l, i); err == nil {
		t.Fatal("revoked but active writer was accepted as quiet")
	}
	if strings.Join(commands, " ") != "status" {
		t.Fatalf("revoked writer was allowed another turn/control: %v", commands)
	}
}

func TestStoppingRetryReusesDurableQuietHandoffAfterCaptureFailure(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setupKind(t, harness.NativeClaude)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(ctx, l, i); err != nil {
		t.Fatal(err)
	}
	failedCapture := false
	var commands []string
	e.onCommand = func(command string) error {
		commands = append(commands, command)
		if command == checkpoint.CaptureCommand && !failedCapture {
			failedCapture = true
			return errors.New("lost helper response")
		}
		return nil
	}
	if _, err = p.Stop(ctx, l, i); err == nil {
		t.Fatal("expected unknown checkpoint after capture failure")
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.registry.Get(ctx, local.Reference)
	if err != nil {
		t.Fatal(err)
	}
	if !local.NativeQuiet || r.Phase != registry.Stopping || r.Receipt != nil {
		t.Fatalf("missing durable quiet handoff: %+v %+v", local, r)
	}
	s, err := p.Stop(ctx, l, i)
	if err != nil || !s.ActualStopped {
		t.Fatalf("same stopped writer recovery: %+v %v", s, err)
	}
	want := "gate status quiesce capture capture finish"
	if strings.Join(commands, " ") != want {
		t.Fatalf("retry reopened native execution: %v", commands)
	}
}
func approvedRuntime() *api.AgentRuntime {
	security := &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true), RunAsNonRoot: ptr.To(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	c := corev1.Container{Name: nativeContainer, Image: "example/native@sha256:" + strings.Repeat("a", 64), SecurityContext: security, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}}}
	helper := *c.DeepCopy()
	helper.Name = sandboxpod.CaptureContainer
	return &api.AgentRuntime{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: fixtureRuntimeName}, Spec: api.AgentRuntimeSpec{ClientConfig: api.RuntimeClientConfig{Harness: "codex"}, WorkloadContainers: []string{nativeContainer}, PodTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{c, helper}, AutomountServiceAccountToken: ptr.To(false), SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532))}}}}}
}
func fixtureArtifact(t *testing.T) ([]byte, checkpoint.Metadata) {
	return fixtureArtifactKind(t, harness.NativeCodex)
}

// builtArtifact is one native kind's stopped checkpoint fixture.
type builtArtifact struct {
	once  sync.Once
	built bool
	data  []byte
	meta  checkpoint.Metadata
}

// fixtureArtifacts caches each native kind's fixture checkpoint. Its Git
// capture is slow, so each kind is built once per test binary.
var fixtureArtifacts sync.Map // kind and note -> *builtArtifact

func fixtureArtifactKind(t *testing.T, kind harness.NativeKind) ([]byte, checkpoint.Metadata) {
	t.Helper()
	return cachedFixtureArtifact(t, kind, "fixture\n")
}

// cachedFixtureArtifact builds, once per test binary, a kind's checkpoint
// whose workspace note holds note, so a test can tell two checkpoints apart.
func cachedFixtureArtifact(t *testing.T, kind harness.NativeKind, note string) ([]byte, checkpoint.Metadata) {
	t.Helper()
	value, _ := fixtureArtifacts.LoadOrStore(string(kind)+"/"+note, &builtArtifact{})
	a := value.(*builtArtifact)
	a.once.Do(func() {
		a.data, a.meta = buildFixtureArtifactKind(t, kind, note, fixtureThread)
		a.built = true
	})
	if !a.built {
		t.Fatalf("%s fixture checkpoint failed to build in another test", kind)
	}
	return bytes.Clone(a.data), a.meta
}

func buildFixtureArtifactKind(t *testing.T, kind harness.NativeKind, note, thread string) ([]byte, checkpoint.Metadata) {
	t.Helper()
	if kind == harness.NativeCopilot {
		data := interrupted.New(t, kind).Start
		meta, err := checkpoint.Inspect(data, fixtureMax)
		if err != nil {
			t.Fatal(err)
		}
		return data, meta
	}
	repo := testutil.PrivateDir(t)
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + repo, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid"}
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("Git fixture: %v %s", err, out)
		}
	}
	git("init", "--quiet", "--template=", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "note"), []byte(note), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "maintenance.auto=false", "commit", "--quiet", "-m", "Fixture")
	home := testutil.PrivateDir(t)
	// Begun from an app, so without the approved instructions.
	rollout := `{"type":"session_meta","payload":{"id":"` + thread + `","cli_version":"0.161.0","cwd":"/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"An app's own instructions."}]}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"fixture"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"fixture"}}
`
	if kind == harness.NativeCodex {
		state := harness.CodexState{ThreadID: thread, Path: "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + thread + ".jsonl", Rollout: []byte(rollout)}
		if err := testutil.WriteUnder(home, state.Path, state.Rollout); err != nil {
			t.Fatal(err)
		}
	} else {
		userID, assistantID := "12345678-1234-1234-1234-123456789abc", "22345678-1234-1234-1234-123456789abc"
		user, _ := json.Marshal(map[string]any{fixtureTypeKey: "user", "sessionId": thread,
			"version": "2.1.27", "uuid": userID, "parentUuid": nil,
			"isSidechain": false, "cwd": repo, "message": map[string]any{"role": "user", "content": "Fixture question"}})
		assistant, _ := json.Marshal(map[string]any{fixtureTypeKey: "assistant", "sessionId": thread,
			"version": "2.1.27", "uuid": assistantID, "parentUuid": userID,
			"isSidechain": false, "cwd": repo, "message": map[string]any{"role": "assistant",
				"content": []map[string]any{{fixtureTypeKey: "text", "text": "Claude fixture complete"}}}})
		path, err := harness.ClaudeProjectPath(repo, thread)
		if err != nil {
			t.Fatal(err)
		}
		state := harness.ClaudeState{ThreadID: thread, Workspace: repo, Path: path,
			Transcript: append(append(append(user, '\n'), assistant...), '\n')}
		if err := testutil.WriteUnder(home, state.Path, state.Transcript); err != nil {
			t.Fatal(err)
		}
	}
	data, meta, err := savedsession.Capture(context.Background(), kind, home, repo, thread, nil, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	return data, meta
}
func setup(t *testing.T) (*Placement, *admissionClient, *protocolExecutor, session.Launch, []byte) {
	return setupKind(t, harness.NativeCodex)
}
func setupKind(t *testing.T, kind harness.NativeKind) (*Placement, *admissionClient, *protocolExecutor, session.Launch, []byte) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	template := &api.AgentTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: fixtureTemplate, Annotations: map[string]string{registry.ManagedTemplateAnnotation: "true"}}, Spec: api.AgentTemplateSpec{Instructions: fixtureInstruction, PolicyRef: api.AgentPolicyReference{Name: fixturePolicy}, RuntimeRef: api.AgentRuntimeReference{Name: fixtureRuntimeName}}}
	policy := &api.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: fixturePolicy}, Spec: api.AgentPolicySpec{AllowedCapabilities: []api.CapabilityKind{api.CapabilityModelInference}, MaxExecutionDuration: metav1.Duration{Duration: time.Hour}}}
	nativeRuntime := approvedRuntime()
	nativeRuntime.Spec.ClientConfig.Harness = string(kind)
	kube := &admissionClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.AgentRun{}, &corev1.Pod{}).WithObjects(template, policy, nativeRuntime).Build()}
	a := map[string]session.Allowance{string(api.CapabilityModelInference): {Units: session.Limit{Bounded: true, Value: 100}, CostMicros: session.Limit{Bounded: true, Value: 1000}}}
	p, err := Open(Config{Harness: kind, Kube: kube, RESTConfig: &rest.Config{Host: "https://fixture.invalid"}, Namespace: fixtureNamespace, TemplateName: fixtureTemplate, Principal: "developer", Directory: filepath.Join(testutil.PrivateDir(t), "profile"), Name: "remote", InstructionDigest: registry.InstructionsDigest(fixtureInstruction), Allowances: a, MaxDuration: time.Hour, MaxCheckpointBytes: fixtureMax})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	// An opened placement waits the production bound; a helper the fixture
	// never ends is not waited for long.
	if p.helperEndWait != helperEndWait {
		t.Fatalf("an opened placement waits %s for the helper's end, not %s", p.helperEndWait, helperEndWait)
	}
	p.helperEndWait = 300 * time.Millisecond
	data, meta := fixtureArtifactKind(t, kind)
	executor := &protocolExecutor{kube: kube, data: data, meta: meta, state: harness.NativePrepared}
	p.exec = executor
	l := session.Launch{Harness: kind, ExecutionID: uuid.NewString(), AllocationID: uuid.NewString(), OperationID: uuid.NewString(), ThreadID: fixtureThread, Epoch: 2, Placement: "remote", InstructionDigest: p.config.InstructionDigest, Deadline: time.Now().Add(30 * time.Minute).UTC(), Allowances: a, CheckpointDigest: meta.SHA256}
	return p, kube, executor, l, data
}

func TestIgnoredSelectionBindsRemoteVisitAndFixedCapture(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setup(t)
	l.IncludeIgnored = []string{"needed.bin", "cache/chosen.bin"}
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	changed := l
	changed.IncludeIgnored = []string{"other.bin"}
	if _, err = p.Prepare(t.Context(), changed, data); err == nil {
		t.Fatal("retained remote operation accepted changed ignored selection")
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.Join(e.captureArgs, " "), "--include-ignored needed.bin --include-ignored cache/chosen.bin") {
		t.Fatalf("fixed helper did not receive selected ignored paths: %v", e.captureArgs)
	}
	if strings.Join(stopped.Receipt.Launch.IncludeIgnored, ",") != "needed.bin,cache/chosen.bin" {
		t.Fatal("trusted stop receipt dropped selection")
	}
}

func TestPrepareActivateStopRetainsExactExecutionAndUsage(t *testing.T) {
	p, kube, e, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	if repeated, err := p.Prepare(ctx, l, data); err != nil || repeated != i || kube.runCreates != 1 {
		t.Fatalf("prepare replay: %+v %v", repeated, err)
	}
	e.lostActivate = true
	if err = p.Activate(ctx, l, i); err == nil {
		t.Fatal("expected lost activation acknowledgement")
	}
	o, err := p.Inspect(ctx, l)
	if err != nil || o.State != session.PlacementActive || o.Incarnation != i {
		t.Fatalf("lost activation recovery: %+v %v", o, err)
	}
	r, err := p.ledger.Reserve(ctx, budget.AccountKey(i.ExecutionID+"/model.inference"), budget.UsageReservation{RequireExisting: true, MaxUnits: 100, MaxCostMicros: 1000, Units: 5, CostMicros: 7})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ledger.Settle(ctx, r, budget.TrustedUsage{Units: 5, CostMicros: 7}); err != nil {
		t.Fatal(err)
	}
	s, err := p.Stop(ctx, l, i)
	if err != nil || !s.ActualStopped || string(s.Checkpoint) != string(data) || s.Receipt.Usage["model.inference"].Units != 5 || e.finishes != 1 {
		t.Fatalf("trusted stop: %+v %v", s, err)
	}
	if repeated, err := p.Stop(ctx, l, i); err != nil || repeated.CheckpointDigest != s.CheckpointDigest || e.finishes != 1 {
		t.Fatalf("stop replay: %+v %v", repeated, err)
	}
	config := p.config
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	o, err = reopened.Inspect(ctx, l)
	if err != nil || o.State != session.PlacementStopped || o.Stopped.Receipt.Usage["model.inference"].CostMicros != 7 {
		t.Fatalf("retained receipt after reopen: %+v %v", o, err)
	}
}
func TestLostActivationBeforeNativeEffectRecoversSamePreparedIncarnation(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	i, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	e.lostActivate = true
	e.skipActivate = true
	if p.Activate(context.Background(), l, i) == nil {
		t.Fatal("expected failure")
	}
	o, err := p.Inspect(context.Background(), l)
	if err != nil || o.State != session.PlacementPrepared || o.Incarnation != i {
		t.Fatalf("inert recovery: %+v %v", o, err)
	}
	e.skipActivate = false
	if err = p.Activate(context.Background(), l, i); err != nil || kube.runCreates != 1 {
		t.Fatalf("same activation: %v", err)
	}
}
func TestMissingRunDoesNotProveLivePodStopped(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.registry.Cancel(ctx, local.Reference); err != nil {
		t.Fatal(err)
	}
	var run api.AgentRun
	if err = kube.Get(ctx, client.ObjectKey{Namespace: fixtureNamespace, Name: runName(l)}, &run); err != nil {
		t.Fatal(err)
	}
	if err = kube.Delete(ctx, &run); err != nil {
		t.Fatal(err)
	}
	o, err := p.Inspect(ctx, l)
	if err != nil || o.State != session.PlacementUnknown || o.Incarnation != i {
		t.Fatalf("missing Run fabricated physical stop: %+v %v", o, err)
	}
}
func TestAbortUsesExactPodAndSealsKnownZeroUsage(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	ctx := context.Background()
	i, err := p.Prepare(ctx, l, data)
	if err != nil {
		t.Fatal(err)
	}
	o, err := p.Abort(ctx, l, i)
	if err != nil || o.State != session.PlacementStopped || o.Stopped == nil || o.Stopped.Receipt == nil ||
		!o.Stopped.ActualStopped || o.Incarnation != i || o.Stopped.Receipt.Usage["model.inference"] != (budget.TrustedUsage{}) {
		t.Fatalf("forced stop: %+v %v", o, err)
	}
	state, err := p.ledger.State(ctx, budget.AccountKey(i.ExecutionID+"/model.inference"))
	if err != nil || state != (budget.State{}) {
		t.Fatalf("account changed on abort: %+v %v", state, err)
	}
	if _, err = p.ledger.Reserve(ctx, budget.AccountKey(i.ExecutionID+"/model.inference"), budget.UsageReservation{MaxUnits: 100, MaxCostMicros: 1000, Units: 1, CostMicros: 1, RequireExisting: true}); err == nil {
		t.Fatal("cancelled known-zero account admitted new reservation")
	}
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.config.AgentNamespace,
		Name: runtimekube.RunName(types.UID(i.ExecutionID)), UID: types.UID(uuid.NewString()),
		Labels: map[string]string{runtimekube.RunUIDLabel: i.ExecutionID, runtimekube.RunNamespaceLabel: p.config.Namespace}}}
	if err = kube.Create(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Inspect(ctx, l); err == nil {
		t.Fatal("retained cancellation receipt replaced exact physical-fence observation")
	}
	if _, err = p.Abort(ctx, l, i); err == nil {
		t.Fatal("known receipt accepted or deleted a replacement Pod")
	}
	var observed corev1.Pod
	if err = kube.Get(ctx, client.ObjectKeyFromObject(replacement), &observed); err != nil || observed.UID != replacement.UID {
		t.Fatalf("receipt replay deleted replacement incarnation: %v", err)
	}
}

func TestCancellationSealsUsedAndOutstandingUsageAndReplaysAfterSettlement(t *testing.T) {
	p, _, _, l, data := setup(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	key := budget.AccountKey(i.ExecutionID + "/model.inference")
	req := budget.UsageReservation{MaxUnits: 100, MaxCostMicros: 1000, Units: 5, CostMicros: 8, RequireExisting: true}
	used, err := p.ledger.Reserve(t.Context(), key, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ledger.Settle(t.Context(), used, budget.TrustedUsage{Units: 3, CostMicros: 5}); err != nil {
		t.Fatal(err)
	}
	req.Units, req.CostMicros = 4, 7
	pending, err := p.ledger.Reserve(t.Context(), key, req)
	if err != nil {
		t.Fatal(err)
	}
	expected := budget.TrustedUsage{Units: 7, CostMicros: 12}
	o, err := p.Abort(t.Context(), l, i)
	if err != nil || o.Stopped == nil || o.Stopped.Receipt == nil ||
		o.Stopped.Receipt.Usage["model.inference"] != expected || len(o.Stopped.Checkpoint) != 0 || o.Stopped.CheckpointDigest != "" {
		t.Fatalf("conservative cancelled usage: %+v %v", o, err)
	}
	if err = p.ledger.Settle(t.Context(), pending, budget.TrustedUsage{Units: 1, CostMicros: 2}); err != nil {
		t.Fatal(err)
	}
	for _, observe := range []func() (session.Observation, error){
		func() (session.Observation, error) { return p.Abort(t.Context(), l, i) },
		func() (session.Observation, error) { return p.Inspect(t.Context(), l) },
	} {
		o, err = observe()
		if err != nil || o.Stopped == nil || o.Stopped.Receipt == nil || o.Stopped.Receipt.Usage["model.inference"] != expected {
			t.Fatalf("cancelled receipt shrank after settlement: %+v %v", o, err)
		}
	}
	config := p.config
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	o, err = reopened.Inspect(t.Context(), l)
	if err != nil || o.Stopped == nil || o.Stopped.Receipt == nil || o.Stopped.Receipt.Usage["model.inference"] != expected {
		t.Fatalf("reopened cancellation receipt changed: %+v %v", o, err)
	}
}

func TestCancellationMissingOrCorruptAccountRemainsUnknownAfterActualFence(t *testing.T) {
	t.Parallel()
	for _, corruption := range []string{"missing", "corrupt"} {
		t.Run(corruption, func(t *testing.T) {
			p, kube, _, l, data := setup(t)
			i, err := p.Prepare(t.Context(), l, data)
			if err != nil {
				t.Fatal(err)
			}
			var accounts api.BudgetLedgerList
			if err = kube.List(t.Context(), &accounts, client.InNamespace(p.config.BudgetNamespace)); err != nil ||
				len(accounts.Items) != 1 {
				t.Fatalf("expected initialized account: %v", err)
			}
			account := &accounts.Items[0]
			if corruption == "missing" {
				err = kube.Delete(t.Context(), account)
			} else {
				account.Spec.State = "corrupt trusted accounting"
				err = kube.Update(t.Context(), account)
			}
			if err != nil {
				t.Fatal(err)
			}
			o, err := p.Abort(t.Context(), l, i)
			if err != nil || o.State != session.PlacementStopped || o.Stopped == nil || !o.Stopped.ActualStopped || o.Stopped.Receipt != nil {
				t.Fatalf("unknown accounting became known zero or writer fence was lost: %+v %v", o, err)
			}
			local, err := p.load(l)
			if err != nil {
				t.Fatal(err)
			}
			r, err := p.registry.Get(t.Context(), local.Reference)
			if err != nil || r.Phase != registry.Cancelled || r.Receipt != nil {
				t.Fatalf("unknown accounting stored a cancellation receipt: %+v %v", r, err)
			}
			if !local.WriterFenced {
				t.Fatal("unknown accounting erased independently observed writer fence")
			}
			if _, err = p.exactPod(t.Context(), r); !apierrors.IsNotFound(err) {
				t.Fatalf("unknown accounting leaked a known-terminated Pod finalizer: %v", err)
			}
			if _, err = p.ledger.State(t.Context(), budget.AccountKey(i.ExecutionID+"/model.inference")); err == nil {
				t.Fatal("cancellation recreated or repaired missing/corrupt accounting")
			}
		})
	}
}

func TestMissingPodWithoutRetainedTerminationCannotSealOrRefund(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	local, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate API object loss without a kubelet termination report. The
	// administrator stripping a finalizer must not manufacture writer evidence.
	pod.Finalizers = nil
	if err = kube.Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if err = kube.Client.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if fenced, fenceErr := p.physicalFence(t.Context(), &local, r); fenceErr != nil || fenced {
		t.Fatalf("API absence became actual writer stop: %v %v", fenced, fenceErr)
	}
	o, err := p.Abort(t.Context(), l, i)
	if err == nil || o.State == session.PlacementStopped || o.Stopped != nil {
		t.Fatalf("absent writer refunded: %+v %v", o, err)
	}
	o, err = p.Inspect(t.Context(), l)
	if err != nil || o.State != session.PlacementUnknown || o.Stopped != nil {
		t.Fatalf("absence replay became stopped: %+v %v", o, err)
	}
	local, r, err = p.retained(t.Context(), l)
	if err != nil || local.WriterFenced || r.Receipt != nil {
		t.Fatalf("absence retained fence/receipt: %+v %+v %v", local, r, err)
	}
	if _, err = p.ledger.Reserve(t.Context(), account(r, api.CapabilityModelInference), budget.UsageReservation{
		RequireExisting: true, MaxUnits: 100, MaxCostMicros: 1000, Units: 1, CostMicros: 1,
	}); err != nil {
		t.Fatalf("unknown writer account was sealed: %v", err)
	}
}

func TestDeleteRetainsPodUntilObservedTerminationAndPersistentFence(t *testing.T) {
	p, kube, _, l, data := setup(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	kube.deferTermination = true
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err = p.Abort(ctx, l, i); err == nil {
		t.Fatal("delete without termination became stopped")
	}
	local, r, err := p.retained(t.Context(), l)
	if err != nil || local.WriterFenced || r.Receipt != nil {
		t.Fatalf("early fence or seal: %+v %+v %v", local, r, err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err != nil || pod.DeletionTimestamp.IsZero() || !sandboxpod.Observe(pod).Agent.Running ||
		!slices.Contains(pod.Finalizers, runtimekube.ManagedWriterFenceFinalizer) {
		t.Fatalf("delete lost writer observation: %+v %v", pod, err)
	}
	pod.Status.ContainerStatuses[0].State = fixtureTermination(pod.Status.ContainerStatuses[0].ContainerID, 137)
	if err = kube.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	o, err := p.Abort(t.Context(), l, i)
	if err != nil || o.State != session.PlacementStopped || o.Stopped == nil || o.Stopped.Receipt == nil {
		t.Fatalf("terminated writer not reconciled: %+v %v", o, err)
	}
	local, _, err = p.retained(t.Context(), l)
	if err != nil || !local.WriterFenced {
		t.Fatalf("physical evidence not persisted: %+v %v", local, err)
	}
	if _, err = p.exactPod(t.Context(), r); !apierrors.IsNotFound(err) {
		t.Fatalf("known termination finalizer leaked: %v", err)
	}
	config := p.config
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	o, err = reopened.Inspect(t.Context(), l)
	if err != nil || o.State != session.PlacementStopped || o.Stopped == nil || o.Stopped.Receipt == nil {
		t.Fatalf("retained terminated fence lost on reopen: %+v %v", o, err)
	}
}

func TestGracefulStopReleasesFenceOnlyAfterCheckpointAndReceipt(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	e.onCommand = func(command string) error {
		if command != helperFinish {
			return nil
		}
		local, r, err := p.retained(t.Context(), l)
		if err != nil {
			return err
		}
		pod, err := p.exactPod(t.Context(), r)
		if err != nil {
			return err
		}
		if !local.WriterFenced || r.Receipt == nil || local.OutputDigest == "" ||
			!slices.Contains(pod.Finalizers, runtimekube.ManagedWriterFenceFinalizer) {
			return errors.New("helper finished before retained fence/checkpoint/receipt")
		}
		return nil
	}
	if _, err = p.Stop(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	local, r, err := p.retained(t.Context(), l)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := p.exactPod(t.Context(), r)
	if err != nil || slices.Contains(pod.Finalizers, runtimekube.ManagedWriterFenceFinalizer) {
		t.Fatalf("normal stop retained finalizer: %+v %v", pod, err)
	}
	if err = kube.Client.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Stop(t.Context(), l, i); err != nil {
		t.Fatalf("graceful removed-Pod replay lost retained fence: %v", err)
	}
	if !local.WriterFenced {
		t.Fatal("graceful fence was not retained")
	}
}

func TestIncompleteRestorePinsPodAndRecoversThroughExplicitPrepare(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	commands := 0
	e.onCommand = func(string) error {
		commands++
		return errors.New("restore helper rejected owned directory permissions")
	}
	if _, err := p.Prepare(t.Context(), l, data); err == nil {
		t.Fatal("helper restore failure hidden")
	}
	local, err := p.load(l)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.registry.Get(t.Context(), local.Reference)
	if err != nil || r.Phase != registry.Bound || r.PodUID == "" {
		t.Fatalf("failed helper did not retain exact inert Pod: %+v %v", r, err)
	}
	before := commands
	o, err := p.Inspect(t.Context(), l)
	if err != nil || o.State != session.PlacementPreparing || o.Incarnation != inc(r) || commands != before {
		t.Fatalf("inspection executed restore or admitted failed preparation: %+v %v", o, err)
	}
	if err = p.Activate(t.Context(), l, o.Incarnation); err == nil || commands != before {
		t.Fatal("incomplete restoration admitted native activation")
	}
	if _, err = p.ledger.State(t.Context(), account(r, api.CapabilityModelInference)); !errors.Is(err, budget.ErrAccountNotFound) {
		t.Fatalf("failed restore or observation initialized authority account: %v", err)
	}
	e.onCommand = nil
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil || i != o.Incarnation {
		t.Fatalf("explicit restore retry changed resources: %+v %v", i, err)
	}
	var run api.AgentRun
	key := client.ObjectKey{Namespace: p.config.Namespace, Name: runName(l)}
	if err = kube.Get(t.Context(), key, &run); err != nil || string(run.UID) != i.ExecutionID {
		t.Fatalf("explicit restore retry replaced exact Run: %v", err)
	}
	r, err = p.registry.Get(t.Context(), local.Reference)
	if err != nil || r.Phase != registry.Prepared {
		t.Fatalf("verified restore failed to become prepared: %+v %v", r, err)
	}
}

func TestOldPartialPreparationObservesAndCancelsWithoutHelperOrAdmission(t *testing.T) {
	t.Parallel()
	p, kube, e, l, data := setup(t)
	local, err := p.persistIntent(l, data)
	if err != nil {
		t.Fatal(err)
	}
	ceilings, err := p.liveProfileInput(t.Context(), l, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.registry.Create(t.Context(), p.registration(l, ceilings))
	if err != nil {
		t.Fatal(err)
	}
	local.Reference = r.Reference
	if err = p.save(local, &r); err != nil {
		t.Fatal(err)
	}
	run, err := p.ensureRun(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = p.registry.BindRun(t.Context(), r.Reference, string(run.UID)); err != nil {
		t.Fatal(err)
	}
	if r.PodUID != "" {
		t.Fatal("old preparation fixture already observed Pod UID")
	}
	commands := 0
	e.onCommand = func(string) error {
		commands++
		return errors.New("old failed helper cannot prepare")
	}
	o, err := p.Inspect(t.Context(), l)
	if err != nil || o.State != session.PlacementPreparing || o.Incarnation.ResourceUID == "" || commands != 0 {
		t.Fatalf("partial preparation observation required helper success: %+v %v", o, err)
	}
	r, err = p.registry.Get(t.Context(), local.Reference)
	if err != nil || r.Phase != registry.Bound || inc(r) != o.Incarnation {
		t.Fatalf("observed partial preparation became admitted: %+v %v", r, err)
	}
	stopped, err := p.Abort(t.Context(), l, o.Incarnation)
	if err != nil || stopped.State != session.PlacementStopped || stopped.Stopped == nil ||
		stopped.Stopped.Receipt != nil || !stopped.Stopped.ActualStopped || commands != 0 {
		t.Fatalf("partial preparation cancellation required helper or invented usage: %+v %v", stopped, err)
	}
	if err = kube.Get(t.Context(), client.ObjectKeyFromObject(run), run); err != nil || !run.Spec.Cancel {
		t.Fatalf("exact Run cancellation not retained: %v", err)
	}
	var pod corev1.Pod
	key := client.ObjectKey{Namespace: p.config.AgentNamespace, Name: runtimekube.RunName(run.UID)}
	if err = kube.Get(t.Context(), key, &pod); !apierrors.IsNotFound(err) {
		t.Fatalf("observed Pod was not physically fenced: %v", err)
	}
	if _, err = p.ledger.State(t.Context(), account(r, api.CapabilityModelInference)); !errors.Is(err, budget.ErrAccountNotFound) {
		t.Fatalf("failed preparation usage silently became initialized zero: %v", err)
	}
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name,
		UID: types.UID(uuid.NewString()), Labels: map[string]string{runtimekube.RunUIDLabel: string(run.UID),
			runtimekube.RunNamespaceLabel: p.config.Namespace}}}
	if err = kube.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Abort(t.Context(), l, o.Incarnation); err == nil {
		t.Fatal("replacement Pod accepted as stopped original incarnation")
	}
	if err = kube.Get(t.Context(), key, &pod); err != nil || pod.UID != replacement.UID {
		t.Fatalf("cancellation deleted replacement Pod: %v", err)
	}
}
func TestRemoteDiskLossAndEpochReplayDoNotCreateFreshAuthority(t *testing.T) {
	t.Parallel()
	p, _, _, l, data := setup(t)
	ctx := context.Background()
	if _, err := p.Prepare(ctx, l, data); err != nil {
		t.Fatal(err)
	}
	other := l
	other.AllocationID = uuid.NewString()
	other.OperationID = uuid.NewString()
	if _, err := p.Prepare(ctx, other, data); err == nil {
		t.Fatal("same epoch accepted different allocation")
	}
	if err := os.Remove(filepath.Join(p.config.Directory, l.AllocationID+recordSuffix)); err != nil {
		t.Fatal(err)
	}
	o, err := p.Inspect(ctx, l)
	if err != nil || o.State != session.PlacementUnknown {
		t.Fatalf("local disk loss fabricated absence: %+v %v", o, err)
	}
	if _, err = Open(p.config); err == nil {
		t.Fatal("second profile owner accepted")
	}
}

func TestClaudePlacementRetainsKindPinAndUsesClaudeCheckpointHome(t *testing.T) {
	t.Parallel()
	p, _, e, l, data := setupKind(t, harness.NativeClaude)
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	_, registered, err := p.retained(t.Context(), l)
	if err != nil || registered.Harness != harness.NativeClaude {
		t.Fatalf("wrong native registration: %+v %v", registered, err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !stopped.ActualStopped || stopped.Receipt == nil {
		t.Fatalf("Claude stop: %+v %v", stopped, err)
	}
	meta, err := checkpoint.Inspect(stopped.Checkpoint, fixtureMax)
	if err != nil || meta.Harness != harness.NativeClaude {
		t.Fatalf("wrong artifact harness: %+v %v", meta, err)
	}
	flags := map[string]string{}
	for index := 2; index+1 < len(e.captureArgs); index += 2 {
		flags[e.captureArgs[index]] = e.captureArgs[index+1]
	}
	if flags["--harness"] != "claude-code" || flags["--home"] != "/workspace/session/claude" {
		t.Fatalf("wrong native capture selection: %v", e.captureArgs)
	}
	changed := l
	changed.Harness = harness.NativeCodex
	if _, err = p.Inspect(t.Context(), changed); err == nil {
		t.Fatal("retained Claude intent accepted changed native kind")
	}
}

// A stopped container never proves a completed Claude turn (ADR 0011), so a
// Claude visit whose container ended without the graceful acknowledgement is an
// exit, whose work is captured as it was (ADR 0101).
func TestExitedClaudeVisitIsCapturedAsItWas(t *testing.T) {
	t.Parallel()
	for _, lostReply := range []bool{false, true} {
		name := "already-terminated"
		if lostReply {
			name = "lost-reply"
		}
		t.Run(name, func(t *testing.T) {
			p, kube, e, l, data := setupKind(t, harness.NativeClaude)
			i, err := p.Prepare(t.Context(), l, data)
			if err != nil {
				t.Fatal(err)
			}
			if err = p.Activate(t.Context(), l, i); err != nil {
				t.Fatal(err)
			}
			if lostReply {
				e.lostQuiesce = true
			} else {
				_, r, retainedErr := p.retained(t.Context(), l)
				if retainedErr != nil {
					t.Fatal(retainedErr)
				}
				pod, podErr := p.pod(t.Context(), r)
				if podErr != nil {
					t.Fatal(podErr)
				}
				pod.Status.ContainerStatuses[0].State = fixtureTermination(pod.Status.ContainerStatuses[0].ContainerID, 0)
				if err = kube.Status().Update(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
			}
			stopped, err := p.Stop(t.Context(), l, i)
			if lostReply {
				// The lost reply leaves the stop unknown; the retry finds the
				// container ended.
				if err == nil {
					t.Fatal("a lost Claude acknowledgement accepted as completion")
				}
				stopped, err = p.Stop(t.Context(), l, i)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(e.captureArgs) < 2 || e.captureArgs[1] != checkpoint.CaptureCommand || stopped.Exit == nil || stopped.ThreadID != fixtureThread ||
				stopped.CheckpointDigest != l.CheckpointDigest || stopped.Receipt == nil ||
				!bytes.Equal(stopped.Checkpoint, data) {
				t.Fatalf("exited Claude visit: captured %v, stopped %+v", e.captureArgs, stopped)
			}
			again, err := p.Stop(t.Context(), l, i)
			if err != nil || !reflect.DeepEqual(again, stopped) {
				t.Fatalf("stop replay: %+v %v", again, err)
			}
		})
	}
}

func TestPlacementRejectsEmptyMismatchedHarnessAndForeignCheckpoint(t *testing.T) {
	t.Parallel()
	for _, kind := range []harness.NativeKind{"", harness.NativeClaude} {
		t.Run(string(kind), func(t *testing.T) {
			p, kube, _, l, data := setup(t)
			l.Harness = kind
			if _, err := p.Prepare(t.Context(), l, data); err == nil {
				t.Fatal("mismatched harness admitted")
			}
			if kube.runCreates != 0 {
				t.Fatal("mismatched kind created a Run")
			}
		})
	}
	p, kube, _, l, _ := setupKind(t, harness.NativeClaude)
	codex, meta := fixtureArtifact(t)
	l.CheckpointDigest = meta.SHA256
	if _, err := p.Prepare(t.Context(), l, codex); err == nil {
		t.Fatal("Claude profile accepted Codex checkpoint")
	}
	if kube.runCreates != 0 {
		t.Fatal("foreign checkpoint created a Run")
	}
	var nativeRuntime api.AgentRuntime
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: fixtureRuntimeName}, &nativeRuntime); err != nil {
		t.Fatal(err)
	}
	nativeRuntime.Spec.ClientConfig.Harness = "codex"
	if err := kube.Update(t.Context(), &nativeRuntime); err != nil {
		t.Fatal(err)
	}
	// The runtime rules gate a new Pod (ADR 0077), so Prepare's check refuses
	// the changed kind.
	if _, err := p.prepareProfile(t.Context(), l, false); err == nil {
		t.Fatal("changed runtime kind admitted")
	}
}

type invalidCreateClient struct{ client.Client }

func (invalidCreateClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewInvalid(api.GroupVersion.WithKind("AgentRun").GroupKind(), obj.GetName(), field.ErrorList{
		field.TooLong(field.NewPath("spec", "task"), "", 16384),
	})
}

// An AgentRun the API server rejects names the field, and callers can still
// recognize the rejection.
func TestEnsureRunNamesTheInvalidField(t *testing.T) {
	t.Parallel()
	p := &Placement{config: Config{Kube: invalidCreateClient{}, Namespace: fixtureNamespace, TemplateName: fixtureTemplate}}
	_, err := p.ensureRun(t.Context(), registry.Record{Registration: registry.Registration{IntendedRunName: "run-1", Task: "work"}})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("ensureRun error no longer satisfies IsInvalid: %v", err)
	}
	if !strings.Contains(err.Error(), "spec.task") || !strings.Contains(err.Error(), "AgentRun run-1") {
		t.Fatalf("ensureRun error does not name the run and field: %v", err)
	}
}

// editFixture applies edit to the stored fixture object named name.
func editFixture[T client.Object](t *testing.T, kube client.Client, name string, object T, edit func(T)) {
	t.Helper()
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: name}, object); err != nil {
		t.Fatal(err)
	}
	edit(object)
	if err := kube.Update(t.Context(), object); err != nil {
		t.Fatal(err)
	}
}

// launchRuntimeFaults break the runtime a launch would run on, each with the
// reason the run's admission would give.
var launchRuntimeFaults = map[string]struct {
	edit   func(*api.AgentRuntime)
	reason string
}{
	"managed shape": {func(rt *api.AgentRuntime) {
		rt.Spec.PodTemplate.Spec.Containers[1].Env = []corev1.EnvVar{{Name: "LEAK", Value: "x"}}
	}, "AgentRuntime native: cannot launch a sandbox: checkpoint helper cannot receive credentials, mounts or workload hooks"},
	"harness": {func(rt *api.AgentRuntime) { rt.Spec.ClientConfig.Harness = string(harness.NativeClaude) },
		`AgentRuntime native: cannot launch a sandbox: managed runtime harness "claude-code" does not match the session's harness "codex"`},
	"template rule": {func(rt *api.AgentRuntime) { rt.Spec.PodTemplate.Spec.Containers[0].Image = "example/native:latest" },
		`AgentRuntime native: cannot launch a sandbox: container "agent" image must be digest pinned`},
}

// A launch whose runtime cannot launch a sandbox is refused by Prepare with
// the reason a run's admission would give (ADR 0067), before a registration
// or AgentRun exists, and its preparation can then be ended. (Activate and
// Attach act on a session whose Pod exists, so they do not apply the runtime
// rules: see runtime_edit_test.go.)
func TestPrepareRefusesARuntimeThatCannotLaunch(t *testing.T) {
	t.Parallel()
	for name, fault := range launchRuntimeFaults {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, kube, _, l, data := setup(t)
			editFixture(t, kube, fixtureRuntimeName, &api.AgentRuntime{}, fault.edit)
			_, err := p.Prepare(t.Context(), l, data)
			var refused *session.StartRefused
			if !errors.As(err, &refused) || refused.Reason != fault.reason {
				t.Fatalf("Prepare error = %v, want a start refusal with reason %q", err, fault.reason)
			}
			if kube.runCreates != 0 {
				t.Fatalf("refused launch created %d AgentRuns", kube.runCreates)
			}
			var cm corev1.ConfigMap
			if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: registry.NameForRun(runName(l))}, &cm); !apierrors.IsNotFound(err) {
				t.Fatalf("refused launch left a registration: %v", err)
			}
			if err := p.AbortPreparation(t.Context(), l); err != nil {
				t.Fatalf("AbortPreparation after the refusal: %v", err)
			}
		})
	}
}

// Authorization is decided before a runtime's rules are reported: a launch
// the policy or the deadline cap denies gets the bare denial even when its
// runtime is also broken, so a denied caller learns nothing about it.
func TestPrepareDeniesBeforeReportingTheRuntime(t *testing.T) {
	t.Parallel()
	denials := map[string]func(*testing.T, *admissionClient, *session.Launch){
		"policy": func(t *testing.T, kube *admissionClient, _ *session.Launch) {
			editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, func(policy *api.AgentPolicy) {
				policy.Spec.AllowedCapabilities = []api.CapabilityKind{api.CapabilityKubernetesRead}
			})
		},
		"deadline cap": func(_ *testing.T, _ *admissionClient, l *session.Launch) {
			l.Deadline = time.Now().Add(2 * time.Hour).UTC()
		},
		"instructions": func(t *testing.T, kube *admissionClient, _ *session.Launch) {
			editFixture(t, kube, fixtureTemplate, &api.AgentTemplate{}, func(template *api.AgentTemplate) {
				template.Spec.Instructions = "Other instructions"
			})
		},
	}
	for name, deny := range denials {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, kube, _, l, data := setup(t)
			editFixture(t, kube, fixtureRuntimeName, &api.AgentRuntime{}, launchRuntimeFaults["managed shape"].edit)
			deny(t, kube, &l)
			_, err := p.Prepare(t.Context(), l, data)
			var rejection *profile.Rejection
			var refused *session.StartRefused
			if errors.As(err, &refused) || !errors.As(err, &rejection) || rejection.Code != profile.CodeDenied {
				t.Fatalf("Prepare error = %v, want the bare denial", err)
			}
		})
	}
}

// A policy without maxExecutionDuration leaves the executor's own maxDuration
// as the only limit on a launch's deadline.
func TestPolicyWithoutDurationUsesExecutorLimit(t *testing.T) {
	t.Parallel()
	p, kube, _, l, _ := setup(t)
	var policy api.AgentPolicy
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: fixturePolicy}, &policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.MaxExecutionDuration = metav1.Duration{}
	if err := kube.Update(t.Context(), &policy); err != nil {
		t.Fatal(err)
	}
	if _, err := p.liveProfileInput(t.Context(), l, false); err != nil {
		t.Fatalf("launch within the executor's limit refused: %v", err)
	}
	l.Deadline = time.Now().Add(2 * time.Hour).UTC()
	var rejection *profile.Rejection
	if _, err := p.liveProfileInput(t.Context(), l, false); !errors.As(err, &rejection) || rejection.Code != profile.CodeDenied {
		t.Fatalf("launch past the executor's limit: err = %v, want denied", err)
	}
}

// clearPolicyDuration removes the fixture policy's maxExecutionDuration.
func clearPolicyDuration(t *testing.T, kube client.Client) {
	t.Helper()
	var policy api.AgentPolicy
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: fixtureNamespace, Name: fixturePolicy}, &policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.MaxExecutionDuration = metav1.Duration{}
	if err := kube.Update(t.Context(), &policy); err != nil {
		t.Fatal(err)
	}
}

// Either cap, the executor's maxDuration or the policy's
// maxExecutionDuration, denies a launch with no deadline (ADR 0056).
func TestCapDeniesLaunchWithoutDeadline(t *testing.T) {
	t.Parallel()
	for name, executorCap := range map[string]time.Duration{"executor": time.Hour, "policy": 0} {
		t.Run(name, func(t *testing.T) {
			p, kube, _, l, _ := setup(t)
			p.config.MaxDuration = executorCap
			if executorCap > 0 {
				clearPolicyDuration(t, kube)
			}
			l.Deadline = time.Time{}
			var rejection *profile.Rejection
			if _, err := p.liveProfileInput(t.Context(), l, false); !errors.As(err, &rejection) || rejection.Code != profile.CodeDenied {
				t.Fatalf("launch without deadline under a cap: err = %v, want denied", err)
			}
		})
	}
}

// With neither cap, a launch without a deadline prepares, activates and
// stops with its checkpoint and sealed usage like any other.
func TestUncappedExecutorRunsLaunchWithoutDeadline(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	p.config.MaxDuration = 0
	clearPolicyDuration(t, kube)
	l.Deadline = time.Time{}
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !stopped.ActualStopped || stopped.Receipt == nil || !stopped.Launch.Deadline.IsZero() {
		t.Fatalf("stop without deadline: %+v %v", stopped, err)
	}
}
