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

// A kubelet that ends a Pod while it downloads the agent's image reports a
// terminal phase and makes up a termination for the container it never
// created. Nothing ran, which only the kubelet's own report of the Pod's end
// shows: not a Pod still ending, nor one that the garbage collector marked for a
// lost node, nor one with any trace of a container.
func TestNeverStartedNeedsTheKubeletsEndAndNoTraceOfTheAgent(t *testing.T) {
	t.Parallel()
	pod := func(change func(*corev1.Pod, *corev1.ContainerStatus)) *corev1.Pod {
		agent := corev1.ContainerStatus{Name: AgentContainer, State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: containerStatusUnknown}}}
		p := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "node-a"}, Status: corev1.PodStatus{Phase: corev1.PodFailed}}
		change(p, &agent)
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, agent)
		return p
	}
	for name, test := range map[string]struct {
		change func(*corev1.Pod, *corev1.ContainerStatus)
		want   bool
	}{
		"ended while the image downloads": {func(*corev1.Pod, *corev1.ContainerStatus) {}, true},
		"ended before its init containers did": {func(_ *corev1.Pod, s *corev1.ContainerStatus) {
			s.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}
		}, true},
		"its helper ran": {func(p *corev1.Pod, _ *corev1.ContainerStatus) {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: CaptureContainer, ContainerID: containerA}}
		}, true},
		"still ending": {func(p *corev1.Pod, _ *corev1.ContainerStatus) { p.Status.Phase = corev1.PodPending }, false},
		"started":      {func(_ *corev1.Pod, s *corev1.ContainerStatus) { s.ContainerID = containerA }, false},
		"running": {func(_ *corev1.Pod, s *corev1.ContainerStatus) {
			s.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		}, false},
		"ran and ended": {func(_ *corev1.Pod, s *corev1.ContainerStatus) { s.State.Terminated.ContainerID = containerA }, false},
		"ran before": {func(_ *corev1.Pod, s *corev1.ContainerStatus) {
			s.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{}
		}, false},
		"node lost": {func(p *corev1.Pod, _ *corev1.ContainerStatus) {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := Observe(pod(test.change))
			if o.NeverStarted != test.want || o.NeverRan() != test.want || o.Agent.Ended() && test.want {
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
