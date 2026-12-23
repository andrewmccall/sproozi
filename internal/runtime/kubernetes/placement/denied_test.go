package placement

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// losingClient loses the reply of its first preparation, which was made.
type losingClient struct {
	*profile.Client
	lose bool
}

func (c *losingClient) Prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	i, err := c.Client.Prepare(ctx, l, data)
	if c.lose && err == nil {
		c.lose = false
		return session.Incarnation{}, errors.New("reply lost")
	}
	return i, err
}

// limitOne gives the fixture's policy a usage limit for one capability.
func limitOne(t *testing.T, kube *admissionClient, capability api.CapabilityKind) {
	t.Helper()
	editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, func(policy *api.AgentPolicy) {
		policy.Spec.Budgets = map[api.CapabilityKind]api.EndpointBudget{capability: {MaxUnits: 5}}
	})
}

// wantEndedStart checks that a move ended with reason, idle with its
// checkpoint, and with nothing left at the cluster that could run.
func wantEndedStart(t *testing.T, home *session.Coordinator, id, digest, reason string, err error) {
	t.Helper()
	refused, ok := errors.AsType[*session.StartRefused](err)
	if !ok || !errors.Is(err, session.ErrStartEnded) || !strings.Contains(refused.Reason, reason) {
		t.Fatalf("denied move: %v, want it ended because %q", err, reason)
	}
	if r, err := home.Inspect(id); err != nil || r.Phase != session.PhaseIdle || r.Checkpoint.Metadata.SHA256 != digest {
		t.Fatalf("after the denied move: %s %v", r.Phase, err)
	}
}

// A session with no limits moves to a cluster whose policy limits one of its
// capabilities. The move ends with that capability named and no other,
// nothing was created for it, and once the limit is gone it moves (ADR 0104).
func TestAPolicyLimitEndsTheMoveNamingItsCapability(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setupUnlimited(t)
	home, _ := startLocal(t, p, l, data, budget.TrustedUsage{Units: 1})
	limited := everyCapability[len(everyCapability)-1]
	limitOne(t, kube, limited)
	_, err := home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
	wantEndedStart(t, home, l.ExecutionID, l.CheckpointDigest, "a usage limit for "+string(limited)+" and", err)
	var records corev1.ConfigMapList
	if err := kube.List(t.Context(), &records); err != nil || len(records.Items) != 0 || kube.runCreates != 0 {
		t.Fatalf("the denied move left %d records, %d runs, %v", len(records.Items), kube.runCreates, err)
	}
}

// The earlier attempt of a denied move may have prepared the session, its
// reply lost. Recover's denial ends the move only after the cluster cancelled
// that registration, which can then never be activated.
func TestADenialAfterAPreparedAttemptCancelsItsRegistration(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setupUnlimited(t)
	home, _ := startLocalThrough(t, p, l, data, budget.TrustedUsage{Units: 1},
		func(c *profile.Client) session.Placement { return &losingClient{Client: c, lose: true} })
	id := l.ExecutionID
	if r, err := home.Move(t.Context(), id, uuid.NewString(), p.config.Name); err == nil || !r.Phase.Starting() {
		t.Fatalf("move with its reply lost: %s %v", r.Phase, err)
	}
	r, err := home.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	launch := *r.Operations[len(r.Operations)-1].Launch
	if phase := registration(t, p, launch).Phase; phase != registry.Prepared {
		t.Fatalf("the lost attempt left the registration %s", phase)
	}
	limitOne(t, kube, everyCapability[0])
	_, err = home.Recover(t.Context(), id)
	wantEndedStart(t, home, id, l.CheckpointDigest, "a usage limit for "+string(everyCapability[0])+" and", err)
	if phase := registration(t, p, launch).Phase; phase != registry.Cancelled {
		t.Fatalf("the ended move left the registration %s", phase)
	}
	if err := p.Activate(t.Context(), launch, inc(registration(t, p, launch))); err == nil {
		t.Fatal("the ended move's registration was activated")
	}
}

// An executor whose instructions changed denies the session's start, and
// still ends it: the denial's own cause doesn't stop its fence.
func TestOtherInstructionsEndTheMove(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setupUnlimited(t)
	p.config.InstructionDigest = strings.Repeat("b", 64)
	home, _ := startLocal(t, p, l, data, budget.TrustedUsage{Units: 1})
	_, err := home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
	wantEndedStart(t, home, l.ExecutionID, l.CheckpointDigest, "without saying why", err)
	if kube.runCreates != 0 {
		t.Fatalf("the denied move created %d runs", kube.runCreates)
	}
}

// waitingMove moves a session with no limits to a cluster whose node still gets
// the image, and returns once the move waits for that Pod.
func waitingMove(t *testing.T) (*Placement, *admissionClient, *session.Coordinator, session.Launch, *corev1.Pod) {
	t.Helper()
	p, kube, _, l, data := setupUnlimited(t)
	kube.queued, kube.reconcile, p.startRound = true, cancelReconcile(t, kube), 200*time.Millisecond
	home, _ := startLocal(t, p, l, data, budget.TrustedUsage{Units: 1})
	r, err := home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
	if !errors.Is(err, session.ErrStartPending) {
		t.Fatalf("move whose run waits: %s %v", r.Phase, err)
	}
	launch := *r.Operations[len(r.Operations)-1].Launch
	pod := pullingPod(t, kube, theRun(t, kube))
	if r, err = home.Recover(t.Context(), l.ExecutionID); !errors.Is(err, session.ErrStartPending) {
		t.Fatalf("a move whose image downloads: %s %v", r.Phase, err)
	}
	return p, kube, home, launch, pod
}

// The cluster can come to deny a moved session while its Pod starts: its policy
// now limits a capability, or its template's instructions changed, for which the
// controller fails the run and deletes the Pod itself. Recover's denial then ends
// the move at once, also while the node can't get the image, but only on proof
// that the Pod's agent doesn't run. Until its kubelet gives that, which the
// writer fence keeps the Pod for whoever deleted it, the start stays pending. Its
// registration can never be activated.
func TestADenialWhileThePodStartsEndsTheMoveOnTheKubeletsReport(t *testing.T) {
	t.Parallel()
	limit := func(t *testing.T, kube *admissionClient, _ *corev1.Pod) { limitOne(t, kube, everyCapability[0]) }
	noImage := func(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
		changePod(t, kube, pod, func(pod *corev1.Pod) {
			for i := range pod.Status.ContainerStatuses {
				pod.Status.ContainerStatuses[i].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "not found"}
			}
		})
		limit(t, kube, pod)
	}
	runs := func(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
		startContainers(t, kube, pod)
		limit(t, kube, pod)
	}
	controllerDeletes := func(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
		editFixture(t, kube, fixtureTemplate, &api.AgentTemplate{}, func(template *api.AgentTemplate) {
			template.Spec.Instructions = "Other instructions."
		})
		setRunStatus(t, kube, theRun(t, kube), api.AgentRunPhaseFailed, "SessionBindingRejected", "not its registration")
		if err := kube.Client.Delete(t.Context(), pod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	limited, aborted := "a usage limit for "+string(everyCapability[0])+" and", "cancelled before its sandbox started"
	for name, test := range map[string]struct {
		deny func(*testing.T, *admissionClient, *corev1.Pod)
		// denied is the reason of the first recover, and later of one after the
		// executor recorded that it aborted the preparation, which it reads
		// before the policy (ADR 0067).
		denied, later string
	}{
		"its node can't get the image":   {noImage, limited, aborted},
		"its agent runs":                 {runs, limited, aborted},
		"the controller deletes its Pod": {controllerDeletes, "without saying why", "failed before its sandbox started: SessionBindingRejected"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("reported at once", func(t *testing.T) {
				t.Parallel()
				p, kube, home, launch, pod := waitingMove(t)
				test.deny(t, kube, pod)
				_, err := home.Recover(t.Context(), launch.ExecutionID)
				wantEndedStart(t, home, launch.ExecutionID, launch.CheckpointDigest, test.denied, err)
				if p.Activate(t.Context(), launch, inc(registration(t, p, launch))) == nil {
					t.Fatal("the ended move's registration was activated")
				}
				assertFencedLatePod(t, p, kube, launch, pod)
			})
			t.Run("reported late", func(t *testing.T) {
				t.Parallel()
				p, kube, home, launch, pod := waitingMove(t)
				kube.deferTermination, p.abortWait = true, 300*time.Millisecond
				test.deny(t, kube, pod)
				for _, reason := range []string{test.denied, test.later} {
					r, err := home.Recover(t.Context(), launch.ExecutionID)
					if !errors.Is(err, session.ErrEndUnproven) || !strings.Contains(err.Error(), reason) || !r.Phase.Starting() {
						t.Fatalf("denied while its agent may run: %s %v, want %q", r.Phase, err, reason)
					}
				}
				changePod(t, kube, pod, func(pod *corev1.Pod) {
					pod.Status.Phase = corev1.PodFailed
					for i := range pod.Status.ContainerStatuses {
						status := &pod.Status.ContainerStatuses[i]
						if status.State = fixtureTermination(status.ContainerID, 137); status.ContainerID == "" {
							status.State = neverCreatedTermination()
						}
					}
				})
				p.abortWait = abortPreparationWait
				_, err := home.Recover(t.Context(), launch.ExecutionID)
				wantEndedStart(t, home, launch.ExecutionID, launch.CheckpointDigest, test.later, err)
				assertFencedLatePod(t, p, kube, launch, pod)
			})
			t.Run("gone unreported", func(t *testing.T) {
				t.Parallel()
				p, kube, home, launch, pod := waitingMove(t)
				kube.deferTermination, p.abortWait = true, 300*time.Millisecond
				test.deny(t, kube, pod)
				if _, err := home.Recover(t.Context(), launch.ExecutionID); !errors.Is(err, session.ErrEndUnproven) {
					t.Fatalf("denied while its agent may run: %v", err)
				}
				// Someone removes the finalizer that kept the Pod.
				var current corev1.Pod
				if err := kube.Get(t.Context(), client.ObjectKeyFromObject(pod), &current); err != nil {
					t.Fatal(err)
				}
				current.Finalizers = nil
				if err := kube.Update(t.Context(), &current); err != nil {
					t.Fatal(err)
				}
				if r, err := home.Recover(t.Context(), launch.ExecutionID); !errors.Is(err, session.ErrEndUnproven) || !r.Phase.Starting() {
					t.Fatalf("Pod gone with no report of its end: %s %v", r.Phase, err)
				}
			})
		})
	}
}
