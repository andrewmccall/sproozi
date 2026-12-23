// Package sandboxpod reads a sandbox Pod's reported status into the facts the
// controller, the gateway and the remote executor decide a run or visit by.
// It holds no client and grants no permission: each binary reads the Pod
// with its own client and RBAC, checks the Pod's identity its own way, and
// passes the Pod here.
package sandboxpod

import corev1 "k8s.io/api/core/v1"

const (
	// AgentContainer runs the harness, or the AgentRun runner. Under a
	// managed session it is the writer.
	AgentContainer = "agent"
	// CaptureContainer is a managed session's checkpoint helper.
	CaptureContainer = "checkpoint"
)

// containerStatusUnknown is the reason the kubelet gives a termination it
// made up for a container its runtime could no longer find.
const containerStatusUnknown = "ContainerStatusUnknown"

// Observation is what one reading of a sandbox Pod shows. Whether the Pod
// exists, and whether it is the expected one, is the reader's: a missing Pod
// means something different to each.
type Observation struct {
	// Phase is the Pod's phase as reported. A managed Pod stays Running
	// while its capture helper runs, whatever its agent did.
	Phase corev1.PodPhase
	// Deleting reports a deletion timestamp: the Pod is going away and must
	// not be given new work, but its containers may still run.
	Deleting bool
	// NeverScheduled reports a Pod no kubelet ever ran: being deleted,
	// assigned to no node and with no container ever started. The API server
	// refuses to bind a Pod that is being deleted to a node, so it never will
	// run.
	NeverScheduled bool
	// NeverStarted reports a Pod that its kubelet ended without ever having
	// seen an agent container, such as while it downloaded the image: a
	// terminal phase, and the termination the kubelet makes up at that end for
	// a container it can't find, with no runtime ID. The phase alone proves
	// nothing, because others set it too (ADR 0105): the Pod garbage collector
	// for a node that may still run the Pod, and a restarted kubelet for a Pod
	// it rejects before it stopped it.
	NeverStarted bool
	// Agent and Capture are the two named containers.
	Agent, Capture Container
}

// Container is one container's reported state. A container with no reported
// status is neither running nor terminated.
type Container struct {
	// Running reports a container running in a runtime that gave it an ID.
	Running bool
	// Terminated is the reported termination, or nil. The kubelet also
	// reports a termination it made up, so only Ended proves the container
	// ran and ended.
	Terminated *Termination
}

// Termination is a reported container termination.
type Termination struct {
	ExitCode int32
	// Message is the container's termination message.
	Message string
	// Proven reports a termination the container runtime gave for this very
	// container: it names the container's runtime ID, has a finish time and
	// is not the kubelet's ContainerStatusUnknown placeholder, which carries
	// exit code 137 for a container that may still be running on a node the
	// kubelet lost.
	Proven bool
}

// Ended reports a proven termination, the only one that fences a writer.
func (c Container) Ended() bool { return c.Terminated != nil && c.Terminated.Proven }

// Observe reads pod. Each container is read from the first status reported
// under its name; the kubelet reports one per container.
func Observe(pod *corev1.Pod) Observation {
	o := Observation{Phase: pod.Status.Phase, Deleting: !pod.DeletionTimestamp.IsZero(),
		Agent: container(pod.Status.ContainerStatuses, AgentContainer), Capture: container(pod.Status.ContainerStatuses, CaptureContainer)}
	o.NeverScheduled = pod.Spec.NodeName == "" && o.Deleting && !started(pod)
	o.NeverStarted = (o.Phase == corev1.PodFailed || o.Phase == corev1.PodSucceeded) &&
		endedUncreated(pod.Status.ContainerStatuses, AgentContainer)
	return o
}

// NeverRan reports a Pod whose agent does not run and never will, and that
// reports no trace of it ever running.
func (o Observation) NeverRan() bool { return o.NeverScheduled || o.NeverStarted }

// endedUncreated reports the mark the kubelet's TerminatePod leaves on the
// named container if no runtime ever reported it: a ContainerStatusUnknown
// termination and no trace of an ID. The kubelet writes it as its last step,
// after it stopped the Pod's containers and saw none running. With an ID, the
// kubelet can also write that termination before it stops the container.
func endedUncreated(statuses []corev1.ContainerStatus, name string) bool {
	for _, s := range statuses {
		if s.Name == name {
			t := s.State.Terminated
			return t != nil && t.Reason == containerStatusUnknown && t.ContainerID == "" && s.ContainerID == "" &&
				s.LastTerminationState.Terminated == nil
		}
	}
	return false
}

func container(statuses []corev1.ContainerStatus, name string) Container {
	for _, s := range statuses {
		if s.Name != name {
			continue
		}
		c := Container{Running: s.State.Running != nil && s.ContainerID != ""}
		if t := s.State.Terminated; t != nil {
			c.Terminated = &Termination{ExitCode: t.ExitCode, Message: t.Message,
				Proven: s.ContainerID != "" && t.ContainerID == s.ContainerID && !t.FinishedAt.IsZero() && t.Reason != containerStatusUnknown}
		}
		return c
	}
	return Container{}
}

// started reports any container of pod, of any kind, that a runtime started.
func started(pod *corev1.Pod) bool {
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses, pod.Status.EphemeralContainerStatuses} {
		for _, c := range statuses {
			if c.ContainerID != "" {
				return true
			}
		}
	}
	return false
}

// imageReasons are the kubelet's reasons for a container whose image it could
// not get.
var imageReasons = map[string]bool{"ErrImagePull": true, "ImagePullBackOff": true, "ErrImageNeverPull": true,
	"InvalidImageName": true, "ImageInspectError": true, "RegistryUnavailable": true, "SignatureValidationFailed": true}

// Waiting says why pod's containers do not all run yet, in the words of the
// scheduler and the kubelet, which the sandbox cannot write. The status does not
// tell a node that downloads an image from one that creates the containers.
func Waiting(pod *corev1.Pod) string {
	if pod.Spec.NodeName == "" {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
				return "no node can run its sandbox: " + c.Message
			}
		}
		return "its sandbox waits for a node"
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, c := range statuses {
			w := c.State.Waiting
			switch {
			case w == nil || w.Message == "":
			case imageReasons[w.Reason]:
				return "its node could not download an image and tries again: " + w.Message
			default:
				return "its node could not start a container: " + w.Reason + ": " + w.Message
			}
		}
	}
	return "its node is starting the sandbox, which can include downloading its image"
}
