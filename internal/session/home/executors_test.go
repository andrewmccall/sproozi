package home

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/google/uuid"
)

const testExecutorName = "engineering"

// testKubeconfig is an absolute path on every platform; selections only record
// it, so the file need not exist.
var testKubeconfig = filepath.Join(os.TempDir(), "fixture", "kubeconfig")

func testSelection(name string) remote.Selection {
	return remote.Selection{Kubeconfig: []string{testKubeconfig}, Context: name, Namespace: "team-a"}
}

// describing returns a discover function that finds one executor per context.
func describing(executors map[string]remote.Executor) func(context.Context, remote.Selection) (remote.Executor, error) {
	return func(_ context.Context, sel remote.Selection) (remote.Executor, error) {
		e, ok := executors[sel.Context]
		if !ok {
			return remote.Executor{}, errors.New(`no cluster executor in namespace "team-a"`)
		}
		e.Selection = sel
		return e, nil
	}
}

func TestReachExecutorRecordsAndReopensIt(t *testing.T) {
	t.Parallel()
	s, _, _, _ := testService(t)
	s.discover = describing(map[string]remote.Executor{
		remote.DefaultContext: {Name: testExecutorName, Harness: harness.NativeCodex, MaxCheckpointBytes: testLimit},
		"file":                {Name: testExecutorName, Harness: harness.NativeCodex, MaxCheckpointBytes: testLimit},
	})
	name, err := s.reachExecutor(t.Context(), testSelection(remote.DefaultContext))
	if err != nil || name != testExecutorName {
		t.Fatalf("reached %q: %v", name, err)
	}
	if _, ok := s.placement(testExecutorName).(*remote.Client); !ok || s.workSource(testExecutorName) == nil {
		t.Fatal("executor is not a placement and a work source")
	}
	// The exit watcher notices a visit on the executor whose harness exited.
	if _, ok := s.placement(testExecutorName).(session.ExitObserver); !ok {
		t.Fatal("the exit watcher cannot ask the executor about exits")
	}
	path := filepath.Join(s.config.Directory, executorsFile)
	// The platform's own privacy rule: owner-only mode bits, or an owner-only ACL
	// on Windows.
	if err := privatefs.Check(path, false); err != nil {
		t.Fatalf("executors record is not private: %v", err)
	}
	// Another context that reaches the same executor re-points the record.
	if name, err = s.reachExecutor(t.Context(), testSelection("file")); err != nil || name != testExecutorName {
		t.Fatalf("second selection: %q %v", name, err)
	}
	reopened := &Service{config: s.config, placements: map[string]session.Placement{}}
	if err = reopened.openExecutors(); err != nil {
		t.Fatal(err)
	}
	client := reopened.remotes[testExecutorName]
	if client == nil || client.Executor().Context != "file" || reopened.placements[testExecutorName] != client {
		t.Fatalf("reopened records: %+v", reopened.remotes)
	}
	// A move to the recorded executor by name passes the destination check.
	if err = s.moveDestinationProblem(testExecutorName); err != nil {
		t.Fatal(err)
	}
}

func TestReachExecutorRefusesANameThatIsTaken(t *testing.T) {
	t.Parallel()
	s, _, _, _ := testService(t)
	s.discover = describing(map[string]remote.Executor{
		"shadow": {Name: testLocal, Harness: harness.NativeCodex, MaxCheckpointBytes: testLimit},
		"alias":  {Name: LocalAlias, Harness: harness.NativeCodex, MaxCheckpointBytes: testLimit},
	})
	for name, want := range map[string]string{
		"shadow":  "this machine's own name",
		"alias":   "this machine's own name",
		"missing": "no cluster executor",
	} {
		_, err := s.reachExecutor(t.Context(), testSelection(name))
		if err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, ErrRejected) {
			t.Errorf("%s: %v, want rejected %q", name, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(s.config.Directory, executorsFile)); !os.IsNotExist(err) {
		t.Fatalf("refused executor was recorded: %v", err)
	}
}

func TestControlRequestsCarryASelectionOnlyForMoveAndPull(t *testing.T) {
	t.Parallel()
	sel := testSelection(remote.DefaultContext)
	id, operation := uuid.NewString(), uuid.NewString()
	for _, tc := range []struct {
		name string
		q    Request
		ok   bool
	}{
		{"move to a context", Request{Action: ActionMove, ID: id, OperationID: operation, Remote: &sel}, true},
		{"move to a name", Request{Action: ActionMove, ID: id, OperationID: operation, Destination: LocalAlias}, true},
		{"move to both", Request{Action: ActionMove, ID: id, OperationID: operation, Destination: "x", Remote: &sel}, false},
		{"move to neither", Request{Action: ActionMove, ID: id, OperationID: operation}, false},
		{"pull from a context", Request{Action: ActionPull, ID: id, OperationID: operation, Remote: &sel}, true},
		{"pull a retained session", Request{Action: ActionPull, ID: id, OperationID: operation}, true},
		{"stop with a context", Request{Action: ActionStop, ID: id, OperationID: operation, Remote: &sel}, false},
		{"relative kubeconfig", Request{Action: ActionPull, ID: id, OperationID: operation,
			Remote: &remote.Selection{Kubeconfig: []string{"kubeconfig"}, Context: "x", Namespace: "y"}}, false},
	} {
		if err := validateRequest(tc.q); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// forgottenPull is an unfinished pull from the executor testExecutorName,
// which this service no longer records, as after its executors file was
// moved aside. A context named for an executor reaches it, and the
// executor's work catalogue is reached.
func forgottenPull(t *testing.T, reached WorkSource, executors ...string) (*Service, *workSourceFixture) {
	t.Helper()
	s, _, source := importedFixture(t)
	id, operation := source.export.ID, source.export.OperationID
	s.SetWorkSources(map[string]WorkSource{testExecutorName: source})
	source.refuseClaim = errUnansweredClaim
	if _, err := s.Pull(t.Context(), id, operation, testExecutorName); err == nil {
		t.Fatal("an unanswered claim finished the pull")
	}
	s.SetWorkSources(nil)
	described := map[string]remote.Executor{}
	for _, name := range executors {
		described[name] = remote.Executor{Name: name, Harness: s.config.Local.Harness, MaxCheckpointBytes: testLimit}
	}
	s.discover = describing(described)
	if reached == nil {
		reached = source
	}
	s.workSourceOf = func(*remote.Client) WorkSource { return reached }
	return s, source
}

// pullThrough is "sproozi pull ID --context NAME".
func pullThrough(t *testing.T, s *Service, source *workSourceFixture, kubeContext string) Response {
	t.Helper()
	sel := testSelection(kubeContext)
	return exchange(t, s, Request{Action: ActionPull, ID: source.export.ID, OperationID: source.export.OperationID,
		Remote: &sel})
}

// A pull with a context that reaches the executor the pull began with,
// which still holds the pull, records the executor again and finishes.
func TestPullWithAContextReachesAForgottenExecutorAgain(t *testing.T) {
	t.Parallel()
	s, source := forgottenPull(t, nil, testExecutorName)
	source.refuseClaim = nil
	if reply := pullThrough(t, s, source, testExecutorName); reply.Error != "" {
		t.Fatalf("pull --context replied %q", reply.Error)
	}
	status, err := s.Status(source.export.ID)
	if err != nil || status.Phase != string(PhaseRetained) || status.Ownership != ownershipHome {
		t.Fatalf("pull --context left %+v %v", status, err)
	}
	if _, err = os.Stat(filepath.Join(s.config.Directory, executorsFile)); err != nil {
		t.Fatalf("the executor was not recorded: %v", err)
	}
}

// Once the executor is recorded again, rm of the unfinished pull asks it,
// and its refusal removes the copy.
func TestRemoveOfAPullWhoseExecutorWasReachedAgain(t *testing.T) {
	t.Parallel()
	s, source := forgottenPull(t, nil, testExecutorName)
	if reply := pullThrough(t, s, source, testExecutorName); reply.Error == "" || s.workSource(testExecutorName) == nil {
		t.Fatalf("pull --context replied %+v, with the claim unanswered", reply)
	}
	source.refuseClaim = claimRefusals["removed"]
	if reply := exchange(t, s, Request{Action: ActionRemove, ID: source.export.ID}); reply.Error != "" {
		t.Fatalf("rm replied %q", reply.Error)
	}
	if _, err := s.readCatalog(source.export.ID); !os.IsNotExist(err) {
		t.Fatalf("rm left the refused pull: %v", err)
	}
}

// notThisPull is an executor's work catalogue that does not hold the pull:
// it never answers a claim.
type notThisPull struct {
	t      *testing.T
	export *work.Export
}

func (n notThisPull) Info(context.Context, string) (work.View, error) { return work.View{}, nil }

func (n notThisPull) CheckpointLimit(context.Context) (int64, error) { return testLimit, nil }

func (n notThisPull) BeginExport(context.Context, string, string) (work.Export, error) {
	if n.export == nil {
		return work.Export{}, claimRefusals["removed"]
	}
	return *n.export, nil
}

func (n notThisPull) Claim(context.Context, string, string, string) (work.Export, error) {
	n.t.Error("claimed from an executor that does not hold the pull")
	return work.Export{}, errors.New("not this pull")
}

// An executor that does not identify itself as the pull's source is refused,
// and nothing is recorded: one of another name, or one of the same name that
// does not hold the pull. The copy then still survives rm.
func TestPullWithAContextRefusesAnotherExecutor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		context, want string
		export        func(work.Export) *work.Export
	}{
		"another name": {"other", `this context reaches the cluster executor "other", but the pull of session ID ` +
			`began with "` + testExecutorName + `"`, nil},
		"no such session": {testExecutorName, "does not hold the pull of session ID", nil},
		"another session": {testExecutorName, "does not hold the pull of session ID", func(e work.Export) *work.Export {
			e.Stopped.ActualStopped = false
			return &e
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reached := notThisPull{t: t}
			s, source := forgottenPull(t, &reached, "other", testExecutorName)
			id := source.export.ID
			if tc.export != nil {
				reached.export = tc.export(source.export)
			}
			reply := pullThrough(t, s, source, tc.context)
			if !reply.Rejected || !strings.Contains(reply.Error, strings.ReplaceAll(tc.want, "ID", id)) {
				t.Fatalf("pull --context replied %+v", reply)
			}
			if s.workSource(testExecutorName) != nil || s.workSource("other") != nil {
				t.Fatal("an executor that does not hold the pull was recorded")
			}
			if _, err := os.Stat(filepath.Join(s.config.Directory, executorsFile)); !os.IsNotExist(err) {
				t.Fatalf("the executors file was written: %v", err)
			}
			removed := exchange(t, s, Request{Action: ActionRemove, ID: id})
			if !removed.Rejected || !strings.Contains(removed.Error, "is still being pulled") {
				t.Fatalf("rm replied %+v", removed)
			}
			if status, err := s.Status(id); err != nil || status.Phase != string(PhaseImporting) ||
				len(pulledCheckpoints(t, s)) != 1 {
				t.Fatalf("the refused executor changed the pull: %+v %v", status, err)
			}
		})
	}
}
