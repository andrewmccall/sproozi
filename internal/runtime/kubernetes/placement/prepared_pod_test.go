package placement

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// cutClient is a home's client whose connection is cut around one request.
type cutClient struct {
	*profile.Client
	cut string
}

// The cuts: the executor made the preparation, or the activation, and its reply
// was lost; or the activation never reached it; or an abort's reply was lost.
const (
	cutPrepareReply  = "prepare reply"
	cutActivate      = "activate"
	cutActivateReply = "activate reply"
	cutAbortReply    = "abort reply"
)

var errCut = errors.New("connection cut")

// cuts reports, once, that the connection is cut at one of these places.
func (c *cutClient) cuts(at string) bool {
	if c.cut != at {
		return false
	}
	c.cut = ""
	return true
}

func (c *cutClient) Prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	i, err := c.Client.Prepare(ctx, l, data)
	if err == nil && c.cuts(cutPrepareReply) {
		return session.Incarnation{}, errCut
	}
	return i, err
}

func (c *cutClient) Activate(ctx context.Context, l session.Launch, i session.Incarnation) error {
	if c.cuts(cutActivate) {
		return errCut
	}
	if err := c.Client.Activate(ctx, l, i); err != nil || !c.cuts(cutActivateReply) {
		return err
	}
	return errCut
}

func (c *cutClient) Abort(ctx context.Context, l session.Launch, i session.Incarnation) (session.Observation, error) {
	o, err := c.Client.Abort(ctx, l, i)
	if err == nil && c.cuts(cutAbortReply) {
		return session.Observation{}, errCut
	}
	return o, err
}

func (c *cutClient) AbortPreparation(ctx context.Context, l session.Launch) error {
	if err := c.Client.AbortPreparation(ctx, l); err != nil || !c.cuts(cutAbortReply) {
		return err
	}
	return errCut
}

// cutMove is a move to a cluster that was cut once its Pod was prepared.
type cutMove struct {
	p      *Placement
	kube   *admissionClient
	home   *session.Coordinator
	remote *cutClient
	launch session.Launch
	pod    *corev1.Pod
}

func newCutMove(t *testing.T, cut string) *cutMove {
	t.Helper()
	p, kube, _, l, data := setupUnlimited(t)
	m := &cutMove{p: p, kube: kube}
	m.home, _ = startLocalThrough(t, p, l, data, budget.TrustedUsage{Units: 1}, func(c *profile.Client) session.Placement {
		m.remote = &cutClient{Client: c, cut: cut}
		return m.remote
	})
	r, err := m.home.Move(t.Context(), l.ExecutionID, uuid.NewString(), p.config.Name)
	if !errors.Is(err, errCut) || !r.Phase.Starting() {
		t.Fatalf("cut move: %s %v", r.Phase, err)
	}
	m.launch = *r.Operations[len(r.Operations)-1].Launch
	pod, found := sandboxPod(t, kube, registration(t, p, m.launch).RunUID)
	if !found {
		t.Fatal("the cut move has no Pod")
	}
	m.pod = pod
	return m
}

// bound makes each wait for the Pod's end short.
func (m *cutMove) bound(wait time.Duration) { m.p.abortWait, m.p.fenceWait = wait, wait }

func (m *cutMove) recover(t *testing.T) (session.Record, error) {
	t.Helper()
	return m.home.Recover(t.Context(), m.launch.ExecutionID)
}

// ends recovers the move and checks that it ended with reason, its work kept and
// its registration cancelled.
func (m *cutMove) ends(t *testing.T, reason string) {
	t.Helper()
	_, err := m.recover(t)
	wantEndedStart(t, m.home, m.launch.ExecutionID, m.launch.CheckpointDigest, reason, err)
	if r := registration(t, m.p, m.launch); r.Phase != registry.Cancelled || r.Receipt == nil {
		t.Fatalf("the ended move left its registration %s, receipt %v", r.Phase, r.Receipt)
	}
}

// staysPending recovers the move twice and checks that neither ends it, and that
// both say what is not shown.
func (m *cutMove) staysPending(t *testing.T) {
	t.Helper()
	for range 2 {
		if r, err := m.recover(t); !errors.Is(err, session.ErrEndUnproven) || !r.Phase.Starting() {
			t.Fatalf("recover of a move whose Pod may run: %s %v", r.Phase, err)
		}
	}
}

// deletePod deletes the Pod as someone else would, before its kubelet reports.
func (m *cutMove) deletePod(t *testing.T) {
	t.Helper()
	if err := m.kube.Client.Delete(t.Context(), m.pod.DeepCopy()); err != nil {
		t.Fatal(err)
	}
}

func (m *cutMove) reportEnd(t *testing.T) {
	t.Helper()
	changePod(t, m.kube, m.pod, func(pod *corev1.Pod) {
		pod.Status.Phase = corev1.PodFailed
		for i := range pod.Status.ContainerStatuses {
			pod.Status.ContainerStatuses[i].State = fixtureTermination(pod.Status.ContainerStatuses[i].ContainerID, 1)
		}
	})
}

// removePod removes the Pod object, whatever finalizer kept it.
func (m *cutMove) removePod(t *testing.T) {
	t.Helper()
	var current corev1.Pod
	err := m.kube.Get(t.Context(), client.ObjectKeyFromObject(m.pod), &current)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	current.Finalizers = nil
	if err := m.kube.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	if err := client.IgnoreNotFound(m.kube.Client.Delete(t.Context(), &current)); err != nil {
		t.Fatal(err)
	}
}

// A move that was cut after the executor prepared it ends with its reason and
// its work kept once its Pod is going, ended or gone, whether or not home got the
// reply of the preparation. It ends only on proof that the agent stopped.
func TestACutMoveEndsOnceItsPreparedPodCannotStart(t *testing.T) {
	t.Parallel()
	for _, cut := range []string{cutPrepareReply, cutActivate} {
		for name, run := range map[string]func(*testing.T, *cutMove){
			"deleted": func(t *testing.T, m *cutMove) {
				m.deletePod(t)
				m.ends(t, "was deleted before the session started")
			},
			"deleted, its end reported late": func(t *testing.T, m *cutMove) {
				m.kube.deferTermination = true
				m.bound(300 * time.Millisecond)
				m.deletePod(t)
				m.staysPending(t)
				m.reportEnd(t)
				_, err := m.recover(t)
				wantEndedStart(t, m.home, m.launch.ExecutionID, m.launch.CheckpointDigest, "", err)
			},
			"ended by itself": func(t *testing.T, m *cutMove) {
				changePod(t, m.kube, m.pod, func(pod *corev1.Pod) {
					pod.Status.ContainerStatuses[0].State = fixtureTermination(pod.Status.ContainerStatuses[0].ContainerID, 3)
				})
				m.ends(t, "ended with exit code 3 before the session started")
			},
			"gone after its end was recorded": func(t *testing.T, m *cutMove) {
				m.remote.cut = cutAbortReply
				m.deletePod(t)
				if r, err := m.recover(t); !errors.Is(err, errCut) || !r.Phase.Starting() {
					t.Fatalf("recover whose abort's reply was lost: %s %v", r.Phase, err)
				}
				m.removePod(t)
				_, err := m.recover(t)
				wantEndedStart(t, m.home, m.launch.ExecutionID, m.launch.CheckpointDigest, "", err)
			},
			"gone, its end never reported": func(t *testing.T, m *cutMove) {
				m.removePod(t)
				m.staysPending(t)
			},
			"unreadable, then alive": func(t *testing.T, m *cutMove) {
				down := func(o client.Object) error {
					if _, ok := o.(*corev1.Pod); ok {
						return errors.New("the API server did not answer")
					}
					return nil
				}
				m.kube.getErr.Store(&down)
				r, err := m.recover(t)
				if err == nil || errors.Is(err, session.ErrEndUnproven) || errors.Is(err, session.ErrStartEnded) || !r.Phase.Starting() {
					t.Fatalf("recover while the API server does not answer: %s %v", r.Phase, err)
				}
				if phase := registration(t, m.p, m.launch).Phase; phase != registry.Prepared {
					t.Fatalf("an unanswered read left the registration %s", phase)
				}
				m.kube.getErr.Store(nil)
				if r, err = m.recover(t); err != nil || r.Phase != session.PhaseActive {
					t.Fatalf("recover once the API server answers: %s %v", r.Phase, err)
				}
			},
		} {
			t.Run("cut at "+cut+"/"+name, func(t *testing.T) {
				t.Parallel()
				run(t, newCutMove(t, cut))
			})
		}
	}
}

// A move whose activation worked, its reply lost, may have been used at the
// cluster. When its Pod then dies, recover records that it started, so its stop
// says that its work since then is lost. It doesn't end as a move that never
// started, with the older checkpoint as if nothing had happened.
func TestAnActivatedMoveWhosePodDiedIsNotEndedAsUnstarted(t *testing.T) {
	t.Parallel()
	for name, reported := range map[string]bool{"reported": true, "not reported yet": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newCutMove(t, cutActivateReply)
			m.deletePod(t)
			if reported {
				m.reportEnd(t)
			}
			r, err := m.recover(t)
			if err != nil || r.Phase != session.PhaseActive || r.Active == nil || r.Active.Launch.AllocationID != m.launch.AllocationID {
				t.Fatalf("recover of a move that was activated: %s %v", r.Phase, err)
			}
			m.reportEnd(t)
			r, err = m.home.Finalize(t.Context(), m.launch.ExecutionID, uuid.NewString())
			if err != nil || r.Phase != session.PhaseIdle {
				t.Fatalf("stop of the dead session: %s %v", r.Phase, err)
			}
			if exit := r.Visits[len(r.Visits)-1].Exit; exit == nil || exit.Lost == "" {
				t.Fatalf("the stop did not say that work was lost: %+v", exit)
			}
		})
	}
}

// The controller fails a run whose Pod died and releases it, so the run names no
// sandbox any more. The finalizer still keeps the Pod, whose end is the proof.
func TestACutMoveEndsAfterTheControllerReleasedItsRun(t *testing.T) {
	t.Parallel()
	m := newCutMove(t, cutActivate)
	m.deletePod(t)
	m.reportEnd(t)
	run := agentRun(t, m.kube, m.launch)
	run.Status.Identity.SandboxName = ""
	setRunStatus(t, m.kube, run, "Failed", "SandboxFailed", "the sandbox was deleted")
	m.ends(t, "was deleted before the session started")
}
