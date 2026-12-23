package sandboxpod

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const containerA = "containerd://a"

// The placement's table (placement/testdata/pod-readings.txt) records every
// site's reading of the native and capture containers, phase, deletion, node
// and init containers. These are the facts it does not reach.

func TestObserveCarriesTheTerminationMessageAndCode(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		Name: AgentContainer, ContainerID: containerA,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ContainerID: containerA, ExitCode: 4, Message: "result", FinishedAt: metav1.Now(), Reason: "Error"}},
	}}}}
	got := Observe(pod).Agent
	if got.Terminated == nil || *got.Terminated != (Termination{ExitCode: 4, Message: "result", Proven: true}) || !got.Ended() || got.Running {
		t.Fatalf("agent = %+v", got)
	}
	if capture := Observe(pod).Capture; capture.Running || capture.Terminated != nil || capture.Ended() {
		t.Fatalf("absent capture container = %+v", capture)
	}
}

func TestAStartedEphemeralContainerMeansThePodRan(t *testing.T) {
	deleted := metav1.NewTime(time.Now())
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deleted}}
	if !Observe(pod).NeverScheduled {
		t.Fatal("deleted unassigned Pod with no started container ran")
	}
	pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: "debug", ContainerID: "containerd://d"}}
	if Observe(pod).NeverScheduled {
		t.Fatal("Pod whose ephemeral container started never ran")
	}
}

// The kubelet reports one status per container. Should two arrive, the
// first is read, and a later proven end does not prove the first one's.
func TestObserveReadsTheFirstStatusOfAContainer(t *testing.T) {
	running := corev1.ContainerStatus{Name: AgentContainer, ContainerID: containerA,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	ended := corev1.ContainerStatus{Name: AgentContainer, ContainerID: "containerd://b",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ContainerID: "containerd://b", FinishedAt: metav1.Now()}}}
	got := Observe(&corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{running, ended}}}).Agent
	if !got.Running || got.Terminated != nil {
		t.Fatalf("agent = %+v", got)
	}
}

// Only the kubelet's own report of a finished Pod shows that an agent it never
// created never will run: a terminal phase, and the termination it makes up, with
// no runtime ID, for a container it could not find once it had ended the Pod. Any
// other writer of the phase, such as the Pod garbage collector for a node that
// may still run the agent, leaves the agent's status as it was. The shapes are
// those of Kubernetes 1.32 to 1.38 (ADR 0105).
func TestNeverStartedNeedsTheKubeletsOwnReportOfTheEnd(t *testing.T) {
	t.Parallel()
	creating := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	madeUp := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: containerStatusUnknown,
		Message: "The container could not be located when the pod was terminated"}}
	// Each case starts from a Pod being deleted whose agent the kubelet last
	// reported waiting.
	for name, test := range map[string]struct {
		change func(*corev1.PodStatus, *corev1.ContainerStatus)
		want   bool
	}{
		"kubelet: ended while the image downloaded": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, s.State = corev1.PodFailed, madeUp
		}, true},
		"kubelet: ended after its helper ran": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, s.State = corev1.PodFailed, madeUp
			p.ContainerStatuses = append(p.ContainerStatuses, corev1.ContainerStatus{Name: CaptureContainer, ContainerID: containerA,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ContainerID: containerA, FinishedAt: metav1.Now()}}})
		}, true},
		"kubelet: ended, and the garbage collector came after": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, s.State = corev1.PodFailed, madeUp
			p.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}}
		}, true},
		"kubelet: still ending": {func(*corev1.PodStatus, *corev1.ContainerStatus) {}, false},
		"kubelet: rejected the Pod": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			*p, *s = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "NodeAffinity", Message: "Pod was rejected: "}, corev1.ContainerStatus{}
		}, false},
		"kubelet: lost a container it created": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, s.State, s.ContainerID = corev1.PodFailed, madeUp, containerA
		}, false},
		"kubelet: lost a container that ran": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, s.State, s.LastTerminationState = corev1.PodFailed, madeUp, madeUp
		}, false},
		"garbage collector: terminating Pod on an out-of-service node, waiting agent": {func(p *corev1.PodStatus, _ *corev1.ContainerStatus) {
			p.Phase = corev1.PodFailed
		}, false},
		"garbage collector: terminating Pod on an out-of-service node, no agent status": {func(p *corev1.PodStatus, s *corev1.ContainerStatus) {
			p.Phase, *s = corev1.PodFailed, corev1.ContainerStatus{}
		}, false},
		"garbage collector: orphaned Pod": {func(p *corev1.PodStatus, _ *corev1.ContainerStatus) {
			p.Phase = corev1.PodFailed
			p.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}}
		}, false},
		"init container ended instead": {func(p *corev1.PodStatus, _ *corev1.ContainerStatus) {
			p.Phase, p.InitContainerStatuses = corev1.PodFailed, []corev1.ContainerStatus{{Name: "init", State: madeUp}}
		}, false},
		"no terminal phase": {func(_ *corev1.PodStatus, s *corev1.ContainerStatus) { s.State = madeUp }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deleted := metav1.Now()
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deleted}, Spec: corev1.PodSpec{NodeName: "node-a"},
				Status: corev1.PodStatus{Phase: corev1.PodPending}}
			agent := corev1.ContainerStatus{Name: AgentContainer, State: creating}
			test.change(&pod.Status, &agent)
			if agent.Name != "" {
				pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, agent)
			}
			o := Observe(pod)
			if o.NeverStarted != test.want || o.NeverRan() != test.want || o.Agent.Ended() {
				t.Fatalf("observation %+v, never started should be %t", o, test.want)
			}
		})
	}
}

// The reason a sandbox does not run yet is the scheduler's or the kubelet's, and
// never what the sandbox wrote.
func TestWaitingNeverRepeatsTheTerminationMessage(t *testing.T) {
	t.Parallel()
	got := Waiting(&corev1.Pod{Spec: corev1.PodSpec{NodeName: "node-a"}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: AgentContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "from the sandbox"}}}}}})
	if got != "its node is starting the sandbox, which can include downloading its image" {
		t.Fatalf("waiting %q", got)
	}
}
