package placement

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const slowRepository = "fixture"

// slowOwner is a cluster executor's owner over the placement, as
// cmd/session-profile composes them, whose runs wait for a Pod.
func slowOwner(t *testing.T) (*work.Owner, *admissionClient) {
	t.Helper()
	open, kube, _ := slowExecutor(t)
	return open(), kube
}

// slowExecutor is slowOwner's executor, which opens its owner, again after a
// restart.
func slowExecutor(t *testing.T) (func() *work.Owner, *admissionClient, *Placement) {
	t.Helper()
	p, kube, e, _, _ := setup(t)
	kube.queued = true
	repo := filepath.Join(testutil.PrivateDir(t), "repository")
	for _, args := range [][]string{{"init", "--quiet", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "-m", "first"}} {
		if output, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	e.initial, e.anyInitial = []byte{}, true
	root := testutil.PrivateDir(t)
	coordinator, err := session.Open(filepath.Join(root, "sessions"), map[string]session.Placement{p.config.Name: p}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	config := work.Config{Directory: filepath.Join(root, "work"), Principal: p.config.Principal,
		Harness: p.config.Harness, Placement: p.config.Name, InstructionDigest: p.config.InstructionDigest,
		Allowances: p.config.Allowances, MaxDuration: p.config.MaxDuration, WorkTokenMaxDuration: time.Hour,
		MaxCheckpointBytes: fixtureMax, Coordinator: coordinator,
		Repositories: map[string]work.Repository{slowRepository: {Snapshot: repo}}, Profiles: p, Terminal: p, Log: t.Output()}
	return func() *work.Owner {
		t.Helper()
		o, err := work.Open(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = o.Close() })
		return o
	}, kube, p
}

// submitSlow submits an interactive session, or a task when it names one.
func submitSlow(t *testing.T, o *work.Owner, task string) string {
	t.Helper()
	q := work.Submit{RequestID: uuid.NewString(), Repository: slowRepository, Harness: harness.NativeCodex,
		Executor: "remote", Mode: work.ModeInteractive}
	if task != "" {
		q.Mode, q.Task = work.ModeTask, task
	}
	v, err := o.Submit(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

func viewOf(t *testing.T, o *work.Owner, id string) work.View {
	t.Helper()
	v, err := o.Info(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// theRun is the one AgentRun of the fixture's namespace, which no retry may
// add to.
func theRun(t *testing.T, kube *admissionClient) *api.AgentRun {
	t.Helper()
	var runs api.AgentRunList
	if err := kube.List(t.Context(), &runs, client.InNamespace(fixtureNamespace)); err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("%d AgentRuns, want one", len(runs.Items))
	}
	return &runs.Items[0]
}

// pullingPod is run's Pod while its node downloads the agent image.
func pullingPod(t *testing.T, kube *admissionClient, run *api.AgentRun) *corev1.Pod {
	t.Helper()
	creating := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	pod, err := createSandboxWith(t.Context(), kube, run, func(pod *corev1.Pod) {
		pod.Spec.NodeName = fixtureNode
		pod.Status.Phase = corev1.PodPending
		for i := range pod.Status.ContainerStatuses {
			pod.Status.ContainerStatuses[i].ContainerID, pod.Status.ContainerStatuses[i].State = "", creating
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

// startContainers makes the kubelet report pod's containers running.
func startContainers(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
	t.Helper()
	changePod(t, kube, pod, func(pod *corev1.Pod) { pod.Status = admittedPod(&api.AgentRun{}).Status })
}

// requireOneStart checks that however long a start waited it made one
// AgentRun, one session registration and one Pod.
func requireOneStart(t *testing.T, kube *admissionClient) {
	t.Helper()
	theRun(t, kube)
	var registrations corev1.ConfigMapList
	if err := kube.List(t.Context(), &registrations, client.InNamespace(fixtureNamespace)); err != nil {
		t.Fatal(err)
	}
	var pods corev1.PodList
	if err := kube.List(t.Context(), &pods); err != nil {
		t.Fatal(err)
	}
	if kube.runCreates != 1 || len(registrations.Items) != 1 || len(pods.Items) != 1 {
		t.Fatalf("one start made %d runs, %d registrations and %d Pods", kube.runCreates, len(registrations.Items), len(pods.Items))
	}
}

// A session the cluster owns whose Pod takes longer to run than one Prepare
// waits, as a first image download does, becomes active by itself, whether it is
// interactive or a task: nobody recovers it, and it makes one run, registration
// and Pod.
func TestAClusterSessionBecomesActiveHoweverLateItsPodRuns(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		task string
		want work.Phase
	}{
		"interactive": {"", work.Phase(session.PhaseActive)},
		// The fixture's agent answers a task at once.
		"task": {"Say hello.", work.PhaseRetained},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o, kube := slowOwner(t)
				id := submitSlow(t, o, test.task)
				time.Sleep(5 * time.Second)
				pod := pullingPod(t, kube, theRun(t, kube))
				time.Sleep(10 * time.Minute)
				if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhasePreparing) {
					t.Fatalf("a session whose image downloads is %s: %s", v.Phase, v.Problem)
				}
				startContainers(t, kube, pod)
				time.Sleep(5 * time.Second)
				if v := viewOf(t, o, id); v.Phase != test.want || v.Problem != "" {
					t.Fatalf("a session whose Pod runs is %s: %s", v.Phase, v.Problem)
				}
				requireOneStart(t, kube)
			})
		})
	}
}

// changePod changes the status of run's Pod, as its kubelet or the scheduler
// would.
func changePod(t *testing.T, kube *admissionClient, pod *corev1.Pod, change func(*corev1.Pod)) {
	t.Helper()
	var current corev1.Pod
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(pod), &current); err != nil {
		t.Fatal(err)
	}
	change(&current)
	if err := kube.Client.Status().Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
}

// While a session waits it says why, in the controller's, the scheduler's or the
// kubelet's own words, as one line without control characters.
func TestAWaitingClusterSessionSaysWhy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o, kube := slowOwner(t)
		id := submitSlow(t, o, "")
		says := func(want string) {
			t.Helper()
			time.Sleep(15 * time.Second)
			if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhasePreparing) || v.Problem != "it waits to start: "+want {
				t.Fatalf("a waiting session is %s: %q, want %q", v.Phase, v.Problem, want)
			}
		}
		says("the cluster has not created its sandbox yet")
		setRunStatus(t, kube, theRun(t, kube), api.AgentRunPhaseQueued, "WaitingForConcurrencyCap", "1 of 1 active runs")
		says("1 of 1 active runs")
		pod, err := createSandboxWith(t.Context(), kube, theRun(t, kube), func(pod *corev1.Pod) {
			pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
				Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/2 nodes are available: 1 node(s) were unschedulable."}}}
		})
		if err != nil {
			t.Fatal(err)
		}
		says("no node can run its sandbox: 0/2 nodes are available: 1 node(s) were unschedulable.")
		var bound corev1.Pod
		if err = kube.Get(t.Context(), client.ObjectKeyFromObject(pod), &bound); err != nil {
			t.Fatal(err)
		}
		bound.Spec.NodeName = fixtureNode
		if err = kube.Update(t.Context(), &bound); err != nil {
			t.Fatal(err)
		}
		changePod(t, kube, pod, func(p *corev1.Pod) { p.Status = corev1.PodStatus{Phase: corev1.PodPending} })
		says("its node is starting the sandbox, which can include downloading its image")
		changePod(t, kube, pod, func(p *corev1.Pod) {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: nativeContainer, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image \"agent\"\x1b[2J\nnot found"}}}}
		})
		says("its node could not download an image and tries again: Back-off pulling image \"agent\" [2J not found")
		startContainers(t, kube, pod)
		time.Sleep(5 * time.Second)
		if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhaseActive) || v.Problem != "" {
			t.Fatalf("a session whose Pod runs is %s: %s", v.Phase, v.Problem)
		}
		requireOneStart(t, kube)
	})
}

// A start that can never succeed ends with its reason and its work kept, however
// long it already waited (ADR 0067).
func TestAWaitingClusterSessionEndsWithItsReasonOnceItCanNeverStart(t *testing.T) {
	t.Parallel()
	ended := func(container int, code int32) func(*testing.T, *admissionClient, *corev1.Pod) {
		return func(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
			changePod(t, kube, pod, func(p *corev1.Pod) {
				p.Status = admittedPod(&api.AgentRun{}).Status
				status := &p.Status.ContainerStatuses[container]
				status.State = fixtureTermination(status.ContainerID, code)
				status.State.Terminated.Message = "written by the sandbox"
			})
		}
	}
	for name, test := range map[string]struct {
		change func(*testing.T, *admissionClient, *corev1.Pod)
		want   string
	}{
		"its run failed": {func(t *testing.T, kube *admissionClient, _ *corev1.Pod) {
			setRunStatus(t, kube, theRun(t, kube), api.AgentRunPhaseFailed, "PolicyChanged", "the policy changed")
		}, "AgentRun %run failed before its sandbox started: PolicyChanged: the policy changed"},
		"its agent ended":  {ended(0, 3), "the agent in sandbox Pod %pod ended with exit code 3 before the session started"},
		"its helper ended": {ended(1, 1), "the checkpoint helper in sandbox Pod %pod ended with exit code 1 before the session started"},
		"its Pod was deleted": {func(t *testing.T, kube *admissionClient, pod *corev1.Pod) {
			if err := kube.Delete(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
		}, "sandbox Pod %pod was deleted before the session started"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o, kube := slowOwner(t)
				kube.reconcile = cancelReconcile(t, kube)
				id := submitSlow(t, o, "")
				time.Sleep(5 * time.Second)
				run := theRun(t, kube)
				pod := pullingPod(t, kube, run)
				time.Sleep(5 * time.Minute)
				test.change(t, kube, pod)
				time.Sleep(time.Minute)
				want := "it can never start: " + strings.NewReplacer("%run", run.Name, "%pod", pod.Name).Replace(test.want)
				if v := viewOf(t, o, id); v.Phase != work.PhaseRetained || v.Problem != want {
					t.Fatalf("a session that can never start is %s: %q, want %q", v.Phase, v.Problem, want)
				}
				if theRun(t, kube); kube.runCreates != 1 {
					t.Fatalf("one start made %d runs", kube.runCreates)
				}
			})
		})
	}
}

// A session the cluster owns that its policy comes to deny while it waits says so
// at once, as for any denial, and recover continues it once it is allowed again.
func TestAWaitingClusterSessionSaysItIsDenied(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o, kube := slowOwner(t)
		id := submitSlow(t, o, "")
		time.Sleep(5 * time.Second)
		pod := pullingPod(t, kube, theRun(t, kube))
		time.Sleep(time.Minute)
		limitOne(t, kube, everyCapability[0])
		time.Sleep(15 * time.Second)
		if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhasePreparing) || !strings.HasPrefix(v.Problem, "denied: ") {
			t.Fatalf("a denied session that waits is %s: %q", v.Phase, v.Problem)
		}
		editFixture(t, kube, fixturePolicy, &api.AgentPolicy{}, func(policy *api.AgentPolicy) { policy.Spec.Budgets = nil })
		if _, err := o.Recover(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		startContainers(t, kube, pod)
		time.Sleep(15 * time.Second)
		if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhaseActive) || v.Problem != "" {
			t.Fatalf("a session that is allowed again is %s: %q", v.Phase, v.Problem)
		}
		requireOneStart(t, kube)
	})
}

// Cancel ends a session that waits for its sandbox at once, the sandbox never
// runs it, and it can be removed.
func TestCancelEndsAWaitingClusterSession(t *testing.T) {
	t.Parallel()
	for _, wait := range []time.Duration{5 * time.Second, 5 * time.Minute} {
		t.Run("after "+wait.String(), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o, kube := slowOwner(t)
				kube.reconcile = cancelReconcile(t, kube)
				id := submitSlow(t, o, "")
				time.Sleep(time.Second)
				pod := pullingPod(t, kube, theRun(t, kube))
				time.Sleep(wait)
				if _, err := o.Stop(t.Context(), id, uuid.NewString()); work.OutcomeCode(err) != profile.CodeConflict {
					t.Fatalf("stop of a session that never ran: %v", err)
				}
				began := time.Now()
				v, err := o.Cancel(t.Context(), id, uuid.NewString())
				if err != nil || v.Phase != work.Phase(session.PhaseCancelled) || time.Since(began) > time.Second {
					t.Fatalf("cancel took %s: %s %v", time.Since(began), v.Phase, err)
				}
				if v.Problem != "" {
					t.Fatalf("a cancelled session still says %q", v.Problem)
				}
				time.Sleep(time.Minute)
				if v = viewOf(t, o, id); v.Phase != work.Phase(session.PhaseCancelled) || kube.runCreates != 1 {
					t.Fatalf("after its cancellation the session is %s, with %d runs", v.Phase, kube.runCreates)
				}
				if !theRun(t, kube).Spec.Cancel {
					t.Fatalf("the cancelled session's run goes on with Pod %s", pod.Name)
				}
				if _, err = o.Remove(t.Context(), id, false); err != nil {
					t.Fatalf("remove of the cancelled session: %v", err)
				}
			})
		})
	}
}

// A kubelet that finishes a download before it ends the Pod, as those before
// Kubernetes 1.38 do, leaves a cancellation unproven until then. The session says
// so within its bound, and a recover ends it once the kubelet reported the end.
//
// It runs in real time: the cancellation holds the session's lock while it waits
// for the kubelet, and the driver can wait for that lock, which stops a synctest
// bubble's clock for good.
func TestCancelDuringALongDownloadEndsOnceTheKubeletReportsIt(t *testing.T) {
	t.Parallel()
	open, kube, p := slowExecutor(t)
	kube.reconcile, kube.deferTermination = cancelReconcile(t, kube), true
	p.startRound, p.abortWait = 200*time.Millisecond, 300*time.Millisecond
	o := open()
	id := submitSlow(t, o, "")
	waits := func(want string) {
		t.Helper()
		if !testutil.Eventually(30*time.Second, func() bool { return viewOf(t, o, id).Problem == "it waits to start: "+want }) {
			t.Fatalf("a waiting session says %q, want %q", viewOf(t, o, id).Problem, want)
		}
	}
	waits("the cluster has not created its sandbox yet")
	pod := pullingPod(t, kube, theRun(t, kube))
	waits("its node is starting the sandbox, which can include downloading its image")
	began := time.Now()
	if v, err := o.Cancel(t.Context(), id, uuid.NewString()); err == nil || time.Since(began) > abortPreparationWait {
		t.Fatalf("cancel during a download took %s: %s %v", time.Since(began), v.Phase, err)
	}
	if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhaseUnknownStop) {
		t.Fatalf("a cancellation the kubelet has not finished is %s: %s", v.Phase, v.Problem)
	}
	changePod(t, kube, pod, func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		for i := range p.Status.ContainerStatuses {
			p.Status.ContainerStatuses[i].State = neverCreatedTermination()
		}
	})
	var v work.View
	var err error
	if !testutil.Eventually(30*time.Second, func() bool {
		v, err = o.Recover(t.Context(), id)
		return err == nil && v.Phase == work.Phase(session.PhaseCancelled) && v.Problem == ""
	}) {
		t.Fatalf("recover once the kubelet ended the Pod: %s %q %v", v.Phase, v.Problem, err)
	}
}

// An executor that restarts while a session waits carries the same start on.
func TestARestartedExecutorCarriesAWaitingStartOn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		open, kube, _ := slowExecutor(t)
		o := open()
		id := submitSlow(t, o, "")
		time.Sleep(5 * time.Second)
		pod := pullingPod(t, kube, theRun(t, kube))
		time.Sleep(3 * time.Minute)
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		o = open()
		time.Sleep(3 * time.Minute)
		startContainers(t, kube, pod)
		time.Sleep(5 * time.Second)
		if v := viewOf(t, o, id); v.Phase != work.Phase(session.PhaseActive) || v.Problem != "" {
			t.Fatalf("a session whose Pod runs is %s: %s", v.Phase, v.Problem)
		}
		requireOneStart(t, kube)
	})
}

// An API server that does not answer for a while doesn't end a wait, and one that
// goes on failing does, with the failure that a recover retries.
func TestAWaitingStartOutlivesAShortOutage(t *testing.T) {
	t.Parallel()
	for name, long := range map[string]bool{"short": false, "long": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				o, kube := slowOwner(t)
				id := submitSlow(t, o, "")
				time.Sleep(5 * time.Second)
				pod := pullingPod(t, kube, theRun(t, kube))
				time.Sleep(3 * time.Minute)
				down := func(client.Object) error { return errors.New("the API server is down") }
				kube.getErr.Store(&down)
				time.Sleep(time.Minute)
				if v := viewOf(t, o, id); v.Problem != "it waits to start: the last attempt to continue it failed; it is tried again" {
					t.Fatalf("during an outage the session says %q", v.Problem)
				}
				if long {
					time.Sleep(5 * time.Minute)
				}
				kube.getErr.Store(nil)
				startContainers(t, kube, pod)
				time.Sleep(time.Minute)
				v := viewOf(t, o, id)
				if long {
					if v.Phase != work.Phase(session.PhasePreparing) || !strings.Contains(v.Problem, "recover this session") {
						t.Fatalf("after a long outage the session is %s: %q", v.Phase, v.Problem)
					}
					if _, err := o.Recover(t.Context(), id); err != nil {
						t.Fatal(err)
					}
					time.Sleep(5 * time.Second)
					v = viewOf(t, o, id)
				}
				if v.Phase != work.Phase(session.PhaseActive) || v.Problem != "" {
					t.Fatalf("once the outage ended the session is %s: %q", v.Phase, v.Problem)
				}
				requireOneStart(t, kube)
			})
		})
	}
}

// A session moved to the cluster, over the executor's protocol, waits in the
// same way: each request ends with why the visit waits, a repeat of the same
// move goes on with it, and it makes one run, registration and Pod.
func TestAMovedVisitIsCarriedOnOverTheProtocol(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	kube.queued = true
	p.startRound = 200 * time.Millisecond
	home, err := session.Open(filepath.Join(testutil.PrivateDir(t), "home"),
		map[string]session.Placement{l.Placement: serveProfile(t, p, l, time.Minute)}, fixtureMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = home.Close() })
	l.Epoch = 1
	if _, err = home.Create(l, data, ""); err != nil {
		t.Fatal(err)
	}
	waits := func(want string) {
		t.Helper()
		r, err := home.Recover(t.Context(), l.ExecutionID)
		pending, ok := errors.AsType[*session.StartPending](err)
		if r.Phase != session.PhasePreparing || !ok || pending.Reason != want {
			t.Fatalf("a visit that waits is %s: %v, want %q", r.Phase, err, want)
		}
	}
	waits("the cluster has not created its sandbox yet")
	pod := pullingPod(t, kube, theRun(t, kube))
	waits("its node is starting the sandbox, which can include downloading its image")
	waits("its node is starting the sandbox, which can include downloading its image")
	startContainers(t, kube, pod)
	if r, err := home.Recover(t.Context(), l.ExecutionID); err != nil || r.Phase != session.PhaseActive {
		t.Fatalf("a visit whose Pod runs is %s: %v", r.Phase, err)
	}
	requireOneStart(t, kube)
}
