package home

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs/privatefstest"
	runtimedocker "github.com/andrewmccall/sproozi/internal/runtime/docker"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/google/uuid"
)

const testNativeUUID = "01a126e8-288d-7350-9b52-627e16048343"
const testCapability = "model.inference"
const testInstructions = "fixture approved developer instruction"
const testLimit = int64(8 << 20)
const testLocal = "local"
const testRemote = "remote"
const testClaudeLocal = "local-claude"
const testIgnoredFile = "needed.bin"

type placementFixture struct {
	// admit is why it refuses every start before anything is created or stopped.
	admit                                          error
	rows                                           map[string]session.Observation
	artifact                                       []byte
	digest                                         string
	remoteName                                     string
	remote                                         bool
	initials, prepares, activations, stops, aborts int
	lostStop, lostActivate, unknownUsage           bool
	// lostPrepare prepares the visit, then loses the reply once.
	lostPrepare bool
	// turnless stops a visit from a workspace with no conversation.
	turnless bool
	exited   *session.Exit
	// ended, when set, changes what a stop found and kept.
	ended func(*session.Stopped)
	// aborting, if set, runs as Abort begins.
	aborting func()
	// attach, when set, runs inside Attach before it returns.
	attach func(context.Context)
	// exitedErr fails Exited; blockExited makes it wait for its context, as
	// an executor that cannot be reached does.
	exitedErr                   error
	blockExited                 bool
	rejectActivate, failInspect bool
	// failInspectOf fails Inspect of one allocation, as Docker does once its
	// prepared supervisor stopped itself at the deadline.
	failInspectOf string
	partialCreate bool
	inspections   int
	charge        int64
	// Non-nil hold channels are closed when the call is reached; the call then
	// waits for its context, as a native turn that has not completed would.
	holdPrepare, holdStop chan struct{}
	// abortEntered, when non-nil, is closed by the first Abort.
	abortEntered chan struct{}
	// unreachableAbort fails Abort, as an unreachable Docker or cluster does.
	unreachableAbort bool
	// onStop, when non-nil, runs once as Stop is reached.
	onStop func()
	// stopErr, when set, fails every Stop before it reaches the visit.
	stopErr error
	// leavesOut is what LeavesOut reports.
	leavesOut *workspace.Omissions
	// cannotStop is what CannotStop reports.
	cannotStop error
	// dialog is what OpenDialog reports.
	dialog string
	// refuse, when set, refuses every Prepare with it, as an executor whose
	// run ended before its sandbox started does.
	refuse error
}

func (p *placementFixture) prepare(l session.Launch) session.Incarnation {
	if r, ok := p.rows[l.AllocationID]; ok && r.State != session.PlacementPreparing {
		return r.Incarnation
	}
	i := session.Incarnation{ExecutionID: l.AllocationID, ResourceUID: uuid.NewString()}
	p.rows[l.AllocationID] = session.Observation{Launch: l, Incarnation: i, State: session.PlacementPrepared}
	return i
}

// Prepare restores a captured workspace for a first visit, which must not name
// a native thread, or the retained checkpoint for any other visit.
func (p *placementFixture) Prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	if p.refuse != nil {
		// The refused preparation is known, so AbortPreparation fences it.
		p.rows[l.AllocationID] = session.Observation{Launch: l, State: session.PlacementPreparing}
		return session.Incarnation{}, p.refuse
	}
	if l.CheckpointDigest == "" {
		if l.ThreadID != "" || len(data) == 0 {
			return session.Incarnation{}, errors.New("initial session fabricated native state")
		}
		p.initials++
		if p.partialCreate {
			p.rows[l.AllocationID] = session.Observation{Launch: l, State: session.PlacementPreparing}
			return session.Incarnation{}, errors.New("partial initial preparation")
		}
	} else {
		meta, err := checkpoint.Inspect(data, MaxCheckpointBytes)
		if err != nil || !l.StartsFrom(meta) {
			return session.Incarnation{}, errors.New("native continuity changed")
		}
		p.prepares++
	}
	i := p.prepare(l)
	if p.lostPrepare {
		p.lostPrepare = false
		return session.Incarnation{}, errors.New("lost prepare reply")
	}
	if p.holdPrepare != nil {
		close(p.holdPrepare)
		<-ctx.Done()
	}
	return i, nil
}
func (p *placementFixture) Activate(_ context.Context, l session.Launch, i session.Incarnation) error {
	r := p.rows[l.AllocationID]
	if r.Incarnation != i {
		return errors.New("wrong incarnation")
	}
	if r.State == session.PlacementActive {
		return nil
	}
	if p.rejectActivate {
		p.activations++
		return errors.New("native version gate rejected activation")
	}
	r.State = session.PlacementActive
	p.rows[l.AllocationID] = r
	p.activations++
	if p.lostActivate {
		p.lostActivate = false
		return errors.New("lost activation reply")
	}
	return nil
}
func (p *placementFixture) Inspect(_ context.Context, l session.Launch) (session.Observation, error) {
	p.inspections++
	if p.failInspect || l.AllocationID == p.failInspectOf {
		return session.Observation{}, errors.New("activation recovery still fails")
	}
	if r, ok := p.rows[l.AllocationID]; ok {
		return r, nil
	}
	return session.Observation{Launch: l, State: session.PlacementAbsent}, nil
}

func (p *placementFixture) CannotStop(context.Context, session.Launch, session.Incarnation) error {
	return p.cannotStop
}

func (p *placementFixture) LeavesOut(context.Context, session.Launch, session.Incarnation) (*workspace.Omissions, error) {
	return p.leavesOut, nil
}
func (p *placementFixture) OpenDialog(context.Context, session.Launch, session.Incarnation) (string, error) {
	return p.dialog, nil
}

// Stop reports the genuine native thread separately; the launch is unchanged.
func (p *placementFixture) Stop(ctx context.Context, l session.Launch, i session.Incarnation) (session.Stopped, error) {
	if hold := p.holdStop; hold != nil {
		p.holdStop = nil
		close(hold)
		<-ctx.Done()
		return session.Stopped{}, ctx.Err()
	}
	if hook := p.onStop; hook != nil {
		p.onStop = nil
		hook()
	}
	if p.stopErr != nil {
		return session.Stopped{}, p.stopErr
	}
	r := p.rows[l.AllocationID]
	if r.Incarnation != i {
		return session.Stopped{}, errors.New("wrong stop incarnation")
	}
	if r.Stopped != nil {
		return *r.Stopped, nil
	}
	p.stops++
	stopped := session.Stopped{Launch: l, Incarnation: i, ActualStopped: true, ThreadID: testNativeUUID, Checkpoint: p.artifact, CheckpointDigest: p.digest, Receipt: p.receipt(l, i)}
	if p.unknownUsage {
		stopped.Receipt = nil
	}
	if p.turnless && l.ThreadID == "" {
		stopped.ThreadID, stopped.Checkpoint, stopped.CheckpointDigest = "", nil, ""
	}
	if p.exited != nil {
		stopped.Exit, stopped.Checkpoint, stopped.CheckpointDigest = p.exited, nil, ""
		if l.ThreadID == "" {
			stopped.ThreadID = ""
		}
	}
	if p.ended != nil {
		p.ended(&stopped)
	}
	r.State = session.PlacementStopped
	r.Stopped = &stopped
	p.rows[l.AllocationID] = r
	if p.lostStop {
		p.lostStop = false
		return session.Stopped{}, errors.New("lost stop reply")
	}
	return stopped, nil
}
func (p *placementFixture) receipt(l session.Launch, i session.Incarnation) *session.Receipt {
	return &session.Receipt{Launch: l, Incarnation: i, Usage: map[string]budget.TrustedUsage{testCapability: {Units: p.charge}}}
}

// Abort fences the writer and seals its usage, as the Docker placement does
// even when an earlier graceful stop could not seal it.
func (p *placementFixture) Exited(ctx context.Context, l session.Launch, i session.Incarnation) (bool, error) {
	if p.blockExited {
		<-ctx.Done()
		return false, ctx.Err()
	}
	if p.exitedErr != nil {
		return false, p.exitedErr
	}
	r := p.rows[l.AllocationID]
	return p.exited != nil && r.Incarnation == i && r.State == session.PlacementActive, nil
}
func (p *placementFixture) Abort(_ context.Context, l session.Launch, i session.Incarnation) (session.Observation, error) {
	if p.aborting != nil {
		p.aborting()
	}
	p.aborts++
	if p.abortEntered != nil {
		close(p.abortEntered)
		p.abortEntered = nil
	}
	if p.unreachableAbort {
		return session.Observation{}, errors.New("docker unreachable")
	}
	r := p.rows[l.AllocationID]
	if r.Incarnation != i {
		return r, errors.New("wrong abort incarnation")
	}
	r.State = session.PlacementStopped
	r.Stopped = &session.Stopped{Launch: l, Incarnation: i, ActualStopped: true, Receipt: p.receipt(l, i)}
	p.rows[l.AllocationID] = r
	return r, nil
}
func (p *placementFixture) AbortPreparation(ctx context.Context, l session.Launch) error {
	r, found := p.rows[l.AllocationID]
	if !found {
		return nil
	}
	_, err := p.Abort(ctx, l, r.Incarnation)
	return err
}
func (p *placementFixture) Attach(ctx context.Context, _ session.Launch, _ session.Incarnation, _ io.Reader, _ io.Writer) error {
	if p.attach != nil {
		p.attach(ctx)
	}
	return nil
}

// template is the workspace and checkpoint every testService starts from.
// Git makes both slow, so they are built once per test binary; each test
// gets a private copy of the workspace.
var template struct {
	once   sync.Once
	built  bool
	root   string
	repo   string
	data   []byte
	digest string
	// captured is the workspace archive Start would capture from the
	// template repository (see startSetup).
	captured []byte
}

// fixturePrefix begins the template directory's name, followed by the process
// ID, so a run a timeout killed leaves a directory the next run removes.
const fixturePrefix = "sproozi-home-fixture-"

func TestMain(m *testing.M) {
	// The tests write host-private files through privatefs; no test can
	// observe a sync, and on macOS each one waits on every process's writes.
	privatefstest.SkipSync()
	// A developer's own HTTPS_PROXY never routes the clients tests build.
	upstreamtest.ClearProxyEnvironment()
	code := m.Run()
	if template.root != "" {
		_ = os.RemoveAll(template.root)
	}
	os.Exit(code)
}

// testWorkspace returns a private copy of the template workspace and its
// checkpoint. The copy keeps each file's mode, so it captures identically.
func testWorkspace(t *testing.T) (string, []byte, string) {
	t.Helper()
	template.once.Do(func() {
		testutil.RemoveAbandoned(fixturePrefix)
		root, err := testutil.FixtureDir(fixturePrefix)
		if err != nil {
			t.Fatal(err)
		}
		template.root = root
		template.repo = filepath.Join(root, "repository")
		createWorkspace(t, template.repo)
		template.data, template.digest = testArtifact(t, template.repo)
		captured, err := checkpoint.CaptureLocal(t.Context(), template.repo, nil, testLimit, testLimit)
		if err != nil {
			t.Fatal(err)
		}
		template.captured = captured
		template.built = true
	})
	if !template.built {
		t.Fatal("fixture workspace failed to build in another test")
	}
	repo := filepath.Join(testutil.PrivateDir(t), "repository")
	if err := os.CopyFS(repo, os.DirFS(template.repo)); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(template.repo, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(template.repo, path)
		if err != nil {
			return err
		}
		return os.Chmod(filepath.Join(repo, rel), info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	return repo, bytes.Clone(template.data), template.digest
}

// startSetup is Start for a test whose subject is not the capture. Capturing
// a workspace runs about nineteen Git processes, and every such test starts
// from the same template, so the retained first execution is created from the
// template's capture (taken once by testWorkspace) instead. Start then finds
// that retained intent, the same path it takes when it recovers an
// interrupted start, and carries out everything after the capture itself:
// the intent checks, cataloguing and the first visit. Tests of the capture
// (ignored-file selection, unusable workspaces, harness arguments, retried
// starts) call Start directly.
//
// The launch is rebuilt here from createWorkspaceExecution's. Start itself
// compares only Harness, OperationID, IncludeIgnored, HarnessArgs, Login,
// CheckpointDigest and Session of it, so a drift in any other field would go
// unnoticed by the starts. TestStartSetupLaunchMatchesStart covers the rest:
// it compares every field of the two launches.
func startSetup(t *testing.T, s *Service, id, operationID, repo string) {
	t.Helper()
	if template.captured == nil {
		t.Fatal("startSetup needs testWorkspace to have built the template")
	}
	until, err := s.executionDeadline("")
	if err != nil {
		t.Fatal(err)
	}
	local, err := s.localFor(s.config.Local.Harness)
	if err != nil {
		t.Fatal(err)
	}
	first := session.Launch{Harness: local.Harness, ExecutionID: id, OperationID: operationID,
		AllocationID: uuid.NewString(), Epoch: 1, Placement: local.Name,
		InstructionDigest: local.InstructionDigest, Deadline: until, Allowances: maps.Clone(s.config.Allowances),
		RemoteName: harness.RemoteName(local.Harness, filepath.Base(repo), id, false)}
	if _, err = s.createExecution(t.Context(), first, "", func() ([]byte, error) { return bytes.Clone(template.captured), nil }); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(t.Context(), id, operationID, repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func createWorkspace(t *testing.T, repo string) {
	t.Helper()
	home := testutil.PrivateDir(t)
	if err := testutil.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "--quiet", "--template=", "-b", "main"}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "-c", "maintenance.auto=false", "commit", "--quiet", "--allow-empty", "-m", "Fixture"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Git fixture: %v %s", err, output)
		}
	}
	if err := testutil.WriteFile(filepath.Join(repo, "unfinished.txt"), []byte("unfinished work\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

// Synthetic native files are unit fixtures only; the production verifier owns
// the empirical stock-client proof and cannot use these as mobility evidence.
func testArtifact(t *testing.T, repo string, includeIgnored ...string) ([]byte, string) {
	t.Helper()
	home := testutil.PrivateDir(t)
	state := harness.CodexState{ThreadID: testNativeUUID, Path: "sessions/2026/10/10/rollout-2026-10-10T18-41-51-" + testNativeUUID + ".jsonl", Rollout: []byte(`{"type":"session_meta","payload":{"id":"` + testNativeUUID + `","cli_version":"0.161.0","cwd":"/workspace"}}
{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + testInstructions + `"}]}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"fixture-turn"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"fixture-turn"}}
`)}
	if err := testutil.WriteUnder(home, state.Path, state.Rollout); err != nil {
		t.Fatal(err)
	}
	data, meta, err := savedsession.Capture(t.Context(), harness.NativeCodex, home, repo, testNativeUUID, includeIgnored, MaxCheckpointBytes)
	if err != nil {
		t.Fatal(err)
	}
	return data, meta.SHA256
}

func (p *placementFixture) AdmitStart(context.Context) error { return p.admit }

func testService(t *testing.T) (*Service, *placementFixture, *placementFixture, string) {
	t.Helper()
	repo, data, digest := testWorkspace(t)
	local := &placementFixture{rows: map[string]session.Observation{}, artifact: data, digest: digest, charge: 2}
	remote := &placementFixture{rows: map[string]session.Observation{}, artifact: data, digest: digest, charge: 3}
	dir := filepath.Join(testutil.PrivateDir(t), "home")
	config := Config{Directory: dir, Local: runtimedocker.PlacementConfig{Harness: harness.NativeCodex, Name: testLocal, InstructionDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(testInstructions))), MaxCheckpointBytes: testLimit, RetainedBytes: 64 << 20}, Allowances: map[string]session.Allowance{testCapability: {Units: session.Limit{Bounded: true, Value: 10}}}}
	placements := map[string]session.Placement{testLocal: local, testRemote: remote}
	coordinator, err := session.Open(filepath.Join(dir, "journal"), placements, MaxCheckpointBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{config: config, duration: time.Hour, stacks: []*localStack{{config: config.Local}}, placements: placements, coordinator: coordinator}
	t.Cleanup(func() { quiesce(s); _ = s.Close() })
	return s, local, remote, repo
}

// testGoroutines holds the goroutines tests start on a service's behalf, such as a
// control handler that keeps running after it replies, or a sweep's checks.
var testGoroutines sync.Map // *Service -> *sync.WaitGroup

// goFor runs f in a goroutine that the service's clean-up waits for.
func goFor(s *Service, f func()) {
	wg, _ := testGoroutines.LoadOrStore(s, &sync.WaitGroup{})
	wg.(*sync.WaitGroup).Go(f)
}

// quiesce waits for every goroutine started with goFor on s. testService
// registers it ahead of the service's Close and the removal of its directory,
// so no goroutine a test started can write there once the test has ended.
func quiesce(s *Service) {
	if wg, ok := testGoroutines.LoadAndDelete(s); ok {
		wg.(*sync.WaitGroup).Wait()
	}
}

func TestStartIgnoredOptInRetainsBytesAndImmutableSelectionAcrossVisits(t *testing.T) {
	t.Parallel()
	s, local, remote, repo := testService(t)
	for name, data := range map[string][]byte{
		".gitignore": []byte("needed.bin\n.env\n"), testIgnoredFile: {0, 1, 255, 254},
		".env": []byte("excluded fixture credential"),
	} {
		if err := os.WriteFile(filepath.Join(repo, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, digest := testArtifact(t, repo, testIgnoredFile)
	local.artifact, local.digest, remote.artifact, remote.digest = data, digest, data, digest
	id, operation := uuid.NewString(), uuid.NewString()
	if _, err := s.Start(t.Context(), id, operation, repo, "", []string{testIgnoredFile}, nil); err != nil {
		t.Fatal(err)
	}
	execution, err := s.coordinator.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	first := execution.Operations[0].Launch
	input, err := os.ReadFile(filepath.Join(s.config.Directory, "journal", "workspaces", execution.Workspace+".workspace"))
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(testutil.PrivateDir(t), "restored")
	if restored, err = savedsession.Restore(t.Context(), input, restored, testLimit); err != nil {
		t.Fatal(err)
	}
	selected, err := os.ReadFile(filepath.Join(restored, testIgnoredFile))
	if err != nil || string(selected) != string([]byte{0, 1, 255, 254}) {
		t.Fatalf("initial selection did not preserve binary bytes: %v", err)
	}
	if _, err = os.Stat(filepath.Join(restored, ".env")); !os.IsNotExist(err) {
		t.Fatal("default excluded ignored file was transferred")
	}
	if len(first.IncludeIgnored) != 1 || first.IncludeIgnored[0] != testIgnoredFile {
		t.Fatal("initial launch omitted the approved ignored file")
	}
	if _, err = s.Start(t.Context(), id, operation, repo, "", nil, nil); err == nil {
		t.Fatal("retry removed immutable ignored selection")
	}
	for _, destination := range []string{testRemote, testLocal, testRemote} {
		status, err := s.Move(t.Context(), id, uuid.NewString(), destination)
		if err != nil {
			t.Fatal(err)
		}
		for _, visit := range status.Session.Visits {
			if len(visit.Launch.IncludeIgnored) != 1 || visit.Launch.IncludeIgnored[0] != testIgnoredFile || len(visit.Receipt.Launch.IncludeIgnored) != 1 || visit.Receipt.Launch.IncludeIgnored[0] != testIgnoredFile {
				t.Fatal("completed visit or sealed receipt lost ignored opt-in")
			}
		}
	}
}

func TestInitialSessionImportRoundTripAndLostReplies(t *testing.T) {
	t.Parallel()
	s, local, remote, repo := testService(t)
	id, startOp, moveOp := uuid.NewString(), uuid.NewString(), uuid.NewString()
	local.lostActivate = true
	if _, err := s.Start(t.Context(), id, startOp, repo, "", nil, nil); err == nil {
		t.Fatal("lost activation reply succeeded")
	}
	status, err := s.Recover(t.Context(), id)
	if err != nil || status.Phase != string(session.PhaseActive) || status.ThreadID != "" {
		t.Fatalf("initial recovery: %+v %v", status, err)
	}
	if local.initials != 1 || local.activations != 1 {
		t.Fatal("retry created or activated another initial execution")
	}
	local.lostStop = true
	if _, err = s.Move(t.Context(), id, moveOp, testRemote); err == nil {
		t.Fatal("lost stop reply succeeded")
	}
	if remote.prepares != 0 {
		t.Fatal("destination prepared before source stop acknowledgement")
	}
	if _, err = s.Move(t.Context(), id, uuid.NewString(), testRemote); err == nil {
		t.Fatal("different first operation superseded retained intent")
	}
	status, err = s.Recover(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if status.ThreadID != testNativeUUID || status.Session.Remaining[testCapability].Units.Value != 8 || status.Session.Epoch != 2 {
		t.Fatalf("import accounting: %+v", status)
	}
	if remote.prepares != 1 || remote.activations != 1 || local.stops != 1 {
		t.Fatal("recovery duplicated a placement")
	}
	deadline := status.Deadline
	status, err = s.Move(t.Context(), id, uuid.NewString(), testLocal)
	if err != nil {
		t.Fatal(err)
	}
	if status.Session.Remaining[testCapability].Units.Value != 5 || status.Session.Epoch != 3 || !status.Session.Active.Launch.Deadline.Equal(deadline) {
		t.Fatalf("round trip widened allowance or deadline: %+v", status)
	}
}

// A first move interrupted after its source stopped resumes after a restart
// as the same retained operation; a different move cannot replace it.
func TestRecoverFirstMoveRetainedBeforeRestart(t *testing.T) {
	s, local, remote, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	local.lostStop = true
	if _, err := s.Move(t.Context(), id, uuid.NewString(), testRemote); err == nil {
		t.Fatal("lost stop reply succeeded")
	}
	var err error
	if err = s.coordinator.Close(); err != nil {
		t.Fatal(err)
	}
	s.coordinator, err = session.Open(filepath.Join(s.config.Directory, "journal"), s.placements, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Move(t.Context(), id, uuid.NewString(), testLocal); err == nil {
		t.Fatal("retained first move was replaced")
	}
	status, err := s.Recover(t.Context(), id)
	if err != nil || status.Session.Phase != session.PhaseActive || remote.activations != 1 {
		t.Fatalf("retained imported move: %+v %v", status, err)
	}
}

func TestRejectedInitialActivationCancelsWithoutInspectingOrCompletingNativeTurn(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	local.rejectActivate = true
	if _, err := s.Start(t.Context(), id, uuid.NewString(), repo, "", nil, nil); err == nil {
		t.Fatal("native activation rejection hidden")
	}
	retained, err := s.coordinator.Inspect(id)
	if err != nil || retained.Phase != session.PhaseActivating || retained.Operations[0].Incarnation == nil {
		t.Fatalf("failed activation lost exact incarnation: %+v %v", retained, err)
	}
	local.failInspect = true
	inspections := local.inspections
	operation := uuid.NewString()
	status, err := s.Cancel(t.Context(), id, operation)
	if err != nil || status.Phase != string(session.PhaseCancelled) {
		t.Fatalf("rejected initial activation cancellation: %+v %v", status, err)
	}
	if local.inspections != inspections || local.activations != 1 || local.aborts != 1 || local.stops != 0 {
		t.Fatal("cancellation inspected, retried activation or required a completed native turn")
	}
	if _, err = s.Cancel(t.Context(), id, operation); err != nil || local.aborts != 1 {
		t.Fatalf("cancel replay changed stopped incarnation: %v", err)
	}
	if _, err = s.Recover(t.Context(), id); err != nil || local.activations != 1 {
		t.Fatalf("cancel recovery reopened activation: %v", err)
	}
}

func TestPartiallyCreatedInitialSessionCancelsWithoutProvisioning(t *testing.T) {
	t.Parallel()
	s, local, remote, repo := testService(t)
	id, operation := uuid.NewString(), uuid.NewString()
	local.partialCreate = true
	if _, err := s.Start(t.Context(), id, operation, repo, "", nil, nil); err == nil {
		t.Fatal("expected failed initial prepare")
	}
	r, err := s.coordinator.Inspect(id)
	if err != nil || r.Operations[0].Incarnation != nil || r.Phase != session.PhasePreparing {
		t.Fatalf("unexpected partial initial: %+v %v", r, err)
	}
	inspections := local.inspections
	local.failInspect = true
	status, err := s.Cancel(t.Context(), id, uuid.NewString())
	if err != nil || status.Phase != string(session.PhaseCancelled) || status.ThreadID != "" {
		t.Fatalf("partial initial cancellation: %+v %v", status, err)
	}
	if local.initials != 1 || local.activations != 0 || local.inspections != inspections || local.aborts != 1 || remote.prepares != 0 {
		t.Fatal("cancellation repeated preparation or native lifecycle")
	}
}

func TestPreparingInitialSessionRetriesCreateOnlyThroughStart(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id, operation := uuid.NewString(), uuid.NewString()
	local.partialCreate = true
	if _, err := s.Start(t.Context(), id, operation, repo, "", nil, nil); err == nil {
		t.Fatal("expected failed initial prepare")
	}
	local.partialCreate = false
	status, err := s.Start(t.Context(), id, operation, repo, "", nil, nil)
	if err != nil || status.Phase != string(session.PhaseActive) || local.initials != 2 || local.activations != 1 {
		t.Fatalf("explicit preparation retry: %+v %v", status, err)
	}
}

func TestUnknownInitialUsageNeverStartsRemoteAndCanCancel(t *testing.T) {
	t.Parallel()
	s, local, remote, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	local.unknownUsage = true
	if _, err := s.Move(t.Context(), id, uuid.NewString(), testRemote); err == nil {
		t.Fatal("unknown initial usage admitted move")
	}
	if remote.prepares != 0 {
		t.Fatal("unknown usage became zero")
	}
	status, err := s.Cancel(t.Context(), id, uuid.NewString())
	if err != nil || status.Phase != string(session.PhaseCancelled) {
		t.Fatalf("initial cancellation: %+v %v", status, err)
	}
	if _, err = s.Move(t.Context(), id, uuid.NewString(), testRemote); err == nil {
		t.Fatal("cancelled session moved")
	}
}

func TestProfileFolderIsBesideTheConfigurationFile(t *testing.T) {
	t.Parallel()
	dir := testutil.PrivateDir(t)
	path := filepath.Join(dir, "config.json")
	home, err := json.Marshal(filepath.Join(dir, "home"))
	if err != nil {
		t.Fatal(err)
	}
	data := `{"directory":` + string(home) + `,"model":"fixture","local":{"Name":"local"PROFILE},` +
		`"maxDuration":"1h","allowances":{"model.inference":{"units":{"bounded":true,"value":10}}}}`
	if err := testutil.WriteFile(path, []byte(strings.Replace(data, "PROFILE", `,"ProfileDirectory":"/x"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path); err == nil {
		t.Fatal("configuration chose its own profile folder")
	}
	if err := testutil.WriteFile(path, []byte(strings.Replace(data, "PROFILE", "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Local.ProfileDirectory != filepath.Join(dir, ProfileFolder) {
		t.Fatalf("profile folder = %q", c.Local.ProfileDirectory)
	}
}

func TestPrivateConfigRejectsAuthorityFieldsAndSharedFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testutil.PrivateDir(t), "config.json")
	for _, data := range []string{`{"directory":"/tmp/home","model":"fixture","local":{"Name":"local"},"maxDuration":"1h","allowances":{"model.inference":{"units":{"bounded":true,"value":10}}},"authorityFromCheckpoint":true}`, `{} {}`} {
		if err := testutil.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadConfig(path); err == nil {
			t.Fatal("invalid configuration admitted")
		}
	}
	if err := makeTestPathPublic(path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path); err == nil {
		t.Fatal("shared administrator file admitted")
	}
}

func TestTerminalInputRetainsPartialBusySuffixAndDetaches(t *testing.T) {
	t.Parallel()
	acks := make(chan terminalFrame, 1)
	var received []byte
	calls := 0
	emit := func(f terminalFrame) error {
		calls++
		n := len(f.Data)
		reply := terminalFrame{Op: terminalWrite}
		switch calls {
		case 1:
			reply.Error = "native terminal input buffer is full"
			n = 0
		case 2:
			n = 2
		}
		received = append(received, f.Data[:n]...)
		reply.Written = n
		acks <- reply
		return nil
	}
	if err := terminalInput(t.Context(), strings.NewReader("abcdef\x1dwithheld"), emit, acks); err != nil {
		t.Fatal(err)
	}
	if string(received) != "abcdef" || calls != 3 {
		t.Fatalf("terminal lost/repeated suffix or sent detach: %q calls=%d", received, calls)
	}
}

// A start that repeats an ID under a new operation is rejected with the
// retained operation, never a hint to try yet another new one.
func TestStartConflictNamesTheRetainedOperation(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	id, operation := uuid.NewString(), uuid.NewString()
	if _, err := s.Start(t.Context(), id, operation, repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := s.Start(t.Context(), id, uuid.NewString(), repo, "", nil, nil)
	want := "home: start intent conflicts with retained launch; " + id + " was started with operation " + operation +
		": to continue it, repeat the original run command with --operation " + operation +
		", or run \"sproozi cancel " + id + "\" to stop and discard it now"
	if !errors.Is(err, ErrRejected) || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestStartSelectsTheRequestedLocalHarnessPerSession(t *testing.T) {
	t.Parallel()
	repo, data, digest := testWorkspace(t)
	codex := &placementFixture{rows: map[string]session.Observation{}, artifact: data, digest: digest, charge: 1}
	claude := &placementFixture{rows: map[string]session.Observation{}, artifact: data, digest: digest, charge: 1}
	dir := filepath.Join(testutil.PrivateDir(t), "home")
	primary := runtimedocker.PlacementConfig{Harness: harness.NativeCodex, Name: testLocal, InstructionDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(testInstructions))), MaxCheckpointBytes: testLimit, RetainedBytes: 64 << 20}
	second := primary
	second.Harness, second.Name = harness.NativeClaude, testClaudeLocal
	placements := map[string]session.Placement{testLocal: codex, testClaudeLocal: claude}
	coordinator, err := session.Open(filepath.Join(dir, "journal"), placements, testLimit)
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Directory: dir, Local: primary, Allowances: map[string]session.Allowance{testCapability: {Units: session.Limit{Bounded: true, Value: 10}}}}
	s := &Service{config: config, duration: time.Hour, stacks: []*localStack{{config: primary}, {config: second}}, placements: placements, coordinator: coordinator}
	t.Cleanup(func() { _ = s.Close() })

	codexID, claudeID := uuid.NewString(), uuid.NewString()
	if _, err = s.Start(t.Context(), codexID, uuid.NewString(), repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	claudeOperation := uuid.NewString()
	if _, err = s.Start(t.Context(), claudeID, claudeOperation, repo, harness.NativeClaude, nil, nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]runtimedocker.PlacementConfig{codexID: primary, claudeID: second} {
		r, err := s.coordinator.Inspect(id)
		if err != nil {
			t.Fatal(err)
		}
		if launch := r.Operations[0].Launch; launch.Harness != want.Harness || launch.Placement != want.Name {
			t.Fatalf("session %s launched %s on %s", id, launch.Harness, launch.Placement)
		}
		if got := s.localDestination(r, testLocal); got != want.Name {
			t.Fatalf("move --to local for %s resolved to %s", want.Harness, got)
		}
		if got := s.localDestination(r, testRemote); got != testRemote {
			t.Fatalf("remote destination rewritten to %s", got)
		}
	}
	if codex.initials != 1 || claude.initials != 1 {
		t.Fatalf("placements prepared codex=%d claude=%d", codex.initials, claude.initials)
	}
	if _, err = s.Start(t.Context(), claudeID, claudeOperation, repo, harness.NativeCodex, nil, nil); err == nil {
		t.Fatal("retry changed an existing session's harness")
	}
	single, _, _, _ := testService(t)
	if _, err = single.Start(t.Context(), uuid.NewString(), uuid.NewString(), repo, harness.NativeClaude, nil, nil); err == nil || !strings.Contains(err.Error(), "not set up in the running service") {
		t.Fatalf("unconfigured harness: %v", err)
	}
}

// Harness arguments belong to the execution: a refused flag never creates one,
// a retry must repeat them, and they keep the execution at home.
func TestStartHarnessArgsAreCheckedAndKeptWithTheExecution(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	id, operation := uuid.NewString(), uuid.NewString()
	_, err := s.Start(t.Context(), id, operation, repo, "", nil, []string{"--sandbox", "read-only"})
	if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "--sandbox") {
		t.Fatalf("refused harness flag: %v", err)
	}
	if _, inspectErr := s.coordinator.Inspect(id); inspectErr == nil {
		t.Fatal("refused harness arguments created an execution")
	}
	args := []string{"--model", "gpt-5.5"}
	status, err := s.Start(t.Context(), id, operation, repo, "", nil, args)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(status.Session.HarnessArgs, args) || !slices.Equal(status.Session.Active.Launch.HarnessArgs, args) {
		t.Fatalf("harness arguments not kept: %+v", status.Session)
	}
	if _, err = s.Start(t.Context(), id, operation, repo, "", nil, nil); !errors.Is(err, ErrRejected) {
		t.Fatalf("retry with other harness arguments: %v", err)
	}
	_, err = s.Move(t.Context(), id, uuid.NewString(), testRemote)
	if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "harness arguments") {
		t.Fatalf("cluster move with harness arguments: %v", err)
	}
}

// A workspace start cannot capture is refused before anything is recorded,
// with the reason and the repair, so the client offers no retry.
func TestStartRejectsWorkspaceProblemsWithRepair(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	plain := testutil.PrivateDir(t)
	for name, tc := range map[string]struct {
		path  string
		limit int64
		want  string
	}{
		"missing": {filepath.Join(plain, "missing"), testLimit, "does not exist; run it on the top-level"},
		"subdirectory": {filepath.Join(repo, "sub"), testLimit, "is inside the repository at " + repo +
			"; try: sproozi run " + repo},
		"not git":           {plain, testLimit, "must be the top-level directory of a Git repository"},
		"too large":         {repo, 100, "local.maxCheckpointBytes is 0.0 MiB: raise it"},
		"too large to hold": {repo, 1, "local.volumeBytes is 0.0 MiB: while no session runs, raise it"},
	} {
		if name == "subdirectory" {
			if err := os.MkdirAll(tc.path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// What a workspace holds is bounded by the volume, its packed file by the limit.
		s.stacks[0].config.MaxCheckpointBytes, s.stacks[0].config.VolumeBytes = tc.limit, 64<<20
		if name == "too large to hold" {
			s.stacks[0].config.MaxCheckpointBytes, s.stacks[0].config.VolumeBytes = testLimit, tc.limit
		}
		id := uuid.NewString()
		_, err := s.Start(t.Context(), id, uuid.NewString(), tc.path, "", nil, nil)
		if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if _, inspectErr := s.coordinator.Inspect(id); !os.IsNotExist(inspectErr) {
			t.Errorf("%s: execution recorded: %v", name, inspectErr)
		}
	}
}

// A harness that exits on its own is noticed: the session stops as failed with
// its exit code and output, and every command names what to do next.
func TestExitedHarnessFailsTheSessionWithItsOutput(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if settled, err := s.settleExit(t.Context(), id); err != nil || settled {
		t.Fatalf("running harness settled as exited: %v %v", settled, err)
	}
	local.exited = &session.Exit{Code: 2, Output: "error: unexpected argument '--bad' found"}
	attach := s.attachProblem(t.Context(), id)
	if attach == nil || !strings.Contains(attach.Error(), "exited with code 2") || !strings.Contains(attach.Error(), "sproozi rm "+id) {
		t.Fatalf("attach to an exited harness: %v", attach)
	}
	status, err := s.Status(id)
	if err != nil || status.Phase != string(PhaseFailed) || status.Exit == nil || status.Exit.Code != 2 ||
		!strings.Contains(status.Exit.Output, "--bad") {
		t.Fatalf("failed status: %+v %v", status, err)
	}
	if stopped, err := s.Stop(t.Context(), id, uuid.NewString()); err != nil || stopped.Phase != string(PhaseFailed) {
		t.Fatalf("stop of a failed session: %+v %v", stopped, err)
	}
	local.exited = nil
	resumed, err := s.Resume(t.Context(), id, uuid.NewString(), nil)
	if err != nil || resumed.Session.Active == nil || resumed.Session.Active.Launch.CheckpointDigest != "" {
		t.Fatalf("resume of a failed session: %+v %v", resumed, err)
	}
}

// A harness stopped at its deadline leaves the session retained, not failed,
// although the supervisor reports a nonzero code.
func TestDeadlineStopRetainsTheSession(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	local.exited = &session.Exit{Code: 1, Deadline: true}
	if settled, err := s.settleExit(t.Context(), id); err != nil || !settled {
		t.Fatalf("deadline stop not settled: %v %v", settled, err)
	}
	status, err := s.Status(id)
	if err != nil || status.Phase != string(PhaseRetained) || status.Exit == nil || !status.Exit.Deadline {
		t.Fatalf("deadline status: %+v %v", status, err)
	}
	if problem := s.attachProblem(t.Context(), id); problem == nil || !strings.Contains(problem.Error(), "is retained") {
		t.Fatalf("attach after a deadline stop: %v", problem)
	}
}

// A cancelled session cannot continue; every refusal points to rm.
func TestCancelledSessionPointsToRemove(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if _, err := s.Cancel(t.Context(), id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []Request{
		{Action: ActionResume, ID: id, OperationID: uuid.NewString()},
		{Action: ActionStop, ID: id, OperationID: uuid.NewString()},
		{Action: ActionAttach, ID: id},
	} {
		r := exchange(t, s, q)
		if !strings.Contains(r.Error, "cancelled") || !strings.Contains(r.Error, "sproozi rm "+id) {
			t.Errorf("%s of a cancelled session replied %+v", q.Action, r)
		}
	}
}

// TestStartSetupLaunchMatchesStart requires the launch startSetup retains to
// equal, field by field, the launch a direct Start retains. Fields are
// compared by reflection, so one added to session.Launch later is compared
// unless it is excluded here. Only what necessarily differs is excluded: the
// IDs (random), the remote-control name that ends with one, and the
// deadline (taken from the clock, so checked to be near instead).
func TestStartSetupLaunchMatchesStart(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	direct, viaSetup := uuid.NewString(), uuid.NewString()
	if _, err := s.Start(t.Context(), direct, uuid.NewString(), repo, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	startSetup(t, s, viaSetup, uuid.NewString(), repo)
	launch := func(id string) session.Launch {
		r, err := s.coordinator.Inspect(id)
		if err != nil {
			t.Fatal(err)
		}
		return *r.Operations[0].Launch
	}
	want, got := launch(direct), launch(viaSetup)
	if want.Deadline.IsZero() || got.Deadline.Sub(want.Deadline).Abs() > time.Minute {
		t.Fatalf("deadlines differ: Start %v, startSetup %v", want.Deadline, got.Deadline)
	}
	// The remote-control name ends with the session's ID.
	if want.RemoteName != harness.RemoteName(want.Harness, filepath.Base(repo), direct, false) ||
		got.RemoteName != harness.RemoteName(want.Harness, filepath.Base(repo), viaSetup, false) {
		t.Fatalf("remote names: Start %q, startSetup %q", want.RemoteName, got.RemoteName)
	}
	for _, name := range []string{"ExecutionID", "OperationID", "AllocationID", "Deadline", "RemoteName"} {
		for _, l := range []*session.Launch{&want, &got} {
			f := reflect.ValueOf(l).Elem().FieldByName(name)
			f.Set(reflect.Zero(f.Type()))
		}
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("startSetup retains a different launch than Start:\nStart:      %+v\nstartSetup: %+v", want, got)
	}
}
