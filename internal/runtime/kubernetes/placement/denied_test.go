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

// The policy can come to limit a capability while the moved session's image
// downloads. Once its Pod runs, the denial ends the move, naming the capability,
// but only after that Pod's agent was seen to stop. Until then the start stays
// pending, and its registration can never be activated.
func TestADenialAfterAWaitFencesThePodThatCame(t *testing.T) {
	t.Parallel()
	limited := "a usage limit for " + string(everyCapability[0]) + " and"
	for name, unproven := range map[string]bool{"the agent stops": false, "the agent is not seen to stop at first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, kube, _, l, data := setupUnlimited(t)
			kube.queued, kube.reconcile, p.startRound = true, cancelReconcile(t, kube), 200*time.Millisecond
			home, _ := startLocal(t, p, l, data, budget.TrustedUsage{Units: 1})
			id := l.ExecutionID
			r, err := home.Move(t.Context(), id, uuid.NewString(), p.config.Name)
			if !errors.Is(err, session.ErrStartPending) {
				t.Fatalf("move whose run waits: %s %v", r.Phase, err)
			}
			launch := *r.Operations[len(r.Operations)-1].Launch
			pod := pullingPod(t, kube, theRun(t, kube))
			limitOne(t, kube, everyCapability[0])
			if r, err = home.Recover(t.Context(), id); !errors.Is(err, session.ErrStartPending) {
				t.Fatalf("a visit whose image downloads: %s %v", r.Phase, err)
			}
			startContainers(t, kube, pod)
			reason := limited
			if unproven {
				kube.deferTermination, p.abortWait = true, 300*time.Millisecond
				r, err = home.Recover(t.Context(), id)
				if !errors.Is(err, session.ErrEndUnproven) || !strings.Contains(err.Error(), limited) || !r.Phase.Starting() {
					t.Fatalf("denied while its agent may run: %s %v", r.Phase, err)
				}
				changePod(t, kube, pod, func(pod *corev1.Pod) {
					pod.Status.Phase = corev1.PodFailed
					pod.Status.ContainerStatuses[0].State = fixtureTermination(pod.Status.ContainerStatuses[0].ContainerID, 137)
				})
				// The executor now refuses its own aborted preparation, before
				// it looks at the policy (ADR 0067).
				p.abortWait, reason = abortPreparationWait, "was cancelled"
			}
			_, err = home.Recover(t.Context(), id)
			wantEndedStart(t, home, id, l.CheckpointDigest, reason, err)
			if p.Activate(t.Context(), launch, inc(registration(t, p, launch))) == nil {
				t.Fatal("the ended move's registration was activated")
			}
			assertFencedLatePod(t, p, kube, launch, pod)
		})
	}
}
