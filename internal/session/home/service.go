package home

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	budgetfile "github.com/andrewmccall/sproozi/internal/budget/file"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/project"
	runtimedocker "github.com/andrewmccall/sproozi/internal/runtime/docker"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

// maxRetainedExecutions bounds the executions the home coordinator retains.
const maxRetainedExecutions = 256

// Service is the home daemon. Every execution, including its first visit, is
// a coordinator record: the coordinator alone prepares, activates, stops,
// cancels and recovers writers. The service adds workspace capture, retention
// bounds, Project approval and the catalogue of durable sessions.
type Service struct {
	mu sync.RWMutex
	// sessions serializes each catalogued durable session. Executions are
	// serialized by the coordinator.
	sessions    session.JournalLocks
	retentionMu sync.Mutex
	storageMu   sync.Mutex
	// intact is the size of the catalogue checkpoints a clean-up has found
	// undamaged, by digest; storageMu guards it.
	intact map[string]int64
	// heldBy is what kept the last clean-up from deleting (held).
	heldBy      atomic.Pointer[string]
	closed      bool
	config      Config
	duration    time.Duration
	stacks      []*localStack
	certs       *certificates
	placements  map[string]session.Placement
	coordinator *session.Coordinator
	// drain ends and settles model calls before the ledger closes.
	drain  *model.Drain
	ledger *budgetfile.Ledger
	// sweepStop ends the periodic recovery of expired reservation leases.
	sweepStop chan struct{}
	// legacySwept records that one recovery of reservations from before
	// leases has succeeded; until then each sweep repeats it.
	legacySwept atomic.Bool
	// remoteMu guards remotes, workSources and the remote entries of
	// placements, which a first move or pull through a context adds.
	remoteMu sync.RWMutex
	remotes  map[string]*remote.Client
	discover func(context.Context, remote.Selection) (remote.Executor, error)
	// workSourceOf, when set, replaces the work catalogue an executor's
	// client reaches; tests set it.
	workSourceOf func(*remote.Client) WorkSource
	// catalogFails, when set, is the result of every catalogue write; tests set it.
	catalogFails atomic.Pointer[error]
	closeOnce    sync.Once
	closeError   error
	workSources  map[string]WorkSource
	// log receives the daemon's operator messages; nil discards them.
	log io.Writer
	// proxy describes the gateway's outgoing proxy, from the environment
	// this process started with, by scheme, host and port only.
	proxy string
	// exitChecks holds the sessions whose exit check runs, and exitProblems
	// the reason each failing one last logged (sweepExits).
	exitChecks, exitProblems sync.Map
	// lateStops are the unfinished stops settleExit repeats.
	lateStops session.LateStops
	// described is what checkpointInfo read of each retained checkpoint, by
	// digest, which names the same bytes for good.
	describedMu sync.Mutex
	described   map[string]describedCheckpoint
}

type describedCheckpoint struct {
	meta    checkpoint.Metadata
	omitted *workspace.Omissions
}

// imageResolver is the part of the Docker engine CheckDocker needs.
type imageResolver interface {
	ImageID(ctx context.Context, reference string) (string, error)
	NetworkExists(ctx context.Context, name string) (bool, error)
}

// Status names the durable session and separately reports its bounded execution.
// Session retains the execution journal schema and its original authority bindings.
type Status struct {
	project.Association
	CheckpointInfo *checkpoint.Metadata `json:"checkpointInfo,omitempty"`
	// Omitted lists the working-tree entries the stop that captured
	// CheckpointInfo left out of it, which a resume does not restore.
	Omitted      *workspace.Omissions `json:"omitted,omitempty"`
	ID           string               `json:"id"`
	ExecutionID  string               `json:"executionId,omitempty"`
	AllocationID string               `json:"allocationId,omitempty"`
	Incarnation  *session.Incarnation `json:"incarnation,omitempty"`
	Harness      harness.NativeKind   `json:"harness"`
	Ownership    string               `json:"ownership"`
	Phase        string               `json:"phase"`
	Placement    string               `json:"placement,omitempty"`
	// InitialStage repeats Phase for existing clients.
	InitialStage string    `json:"initialStage"`
	ThreadID     string    `json:"threadId,omitempty"`
	Deadline     time.Time `json:"deadline,omitzero"`
	// Login is the named login a harness that signs in itself uses; empty
	// when the gateway holds its credential.
	Login string `json:"login,omitempty"`
	// RemoteName is what the harness's vendor lists the session as while it is
	// controlled remotely.
	RemoteName string `json:"remoteName,omitempty"`
	// RemoteOn: a person switched remote control on, and it is still allowed.
	RemoteOn bool `json:"remoteOn,omitempty"`
	// RemoteUnknown says that remote control of a session that can't be used may
	// still be on.
	RemoteUnknown bool `json:"remoteUnknown,omitempty"`
	// Exit describes a harness that exited on its own and stopped the session.
	Exit    *session.Exit   `json:"exit,omitempty"`
	Session *session.Record `json:"session,omitempty"`
	// Problem says why a session can't be used, and Next is what gets out of it,
	// if that is known, or what finishes an unfinished stop.
	Problem string `json:"problem,omitempty"`
	Next    string `json:"next,omitempty"`
	// Waiting is what an unfinished stop last waited for, while the session is
	// stopping and that is known.
	Waiting string `json:"waiting,omitempty"`
	// ClusterUnknown says that a damaged session may still run in a cluster:
	// what would tell is lost.
	ClusterUnknown bool `json:"clusterUnknown,omitempty"`
	// StillRunning says that a session that can't be used has a container running
	// on this machine.
	StillRunning bool `json:"stillRunning,omitempty"`
}

// Verdict is what a person who confirms the removal of a session that can't be used
// was told about it, or "" for one that can.
func (s Status) Verdict() string {
	if s.Problem == "" {
		return ""
	}
	return s.Phase + ": " + s.Problem
}

// executionStatus reports an execution and its current visit: the active one,
// otherwise the last stopped one, otherwise the first visit still starting.
func executionStatus(r session.Record) Status {
	if r.ID == "" {
		return Status{}
	}
	out := Status{ID: cmp.Or(r.Session, r.ID), ExecutionID: r.ID, Harness: r.Harness, Ownership: ownershipHome,
		Phase: string(r.Phase), InitialStage: string(r.Phase), ThreadID: r.ThreadID, Deadline: r.Deadline, Session: &r}
	var launch *session.Launch
	var incarnation *session.Incarnation
	switch {
	case r.Active != nil:
		launch, incarnation = &r.Active.Launch, &r.Active.Incarnation
	case len(r.Visits) > 0:
		last := &r.Visits[len(r.Visits)-1]
		launch, incarnation = &last.Launch, &last.Incarnation
	default:
		launch, incarnation = r.Operations[0].Launch, r.Operations[0].Incarnation
	}
	out.Placement, out.AllocationID, out.Login = launch.Placement, launch.AllocationID, launch.Login
	out.RemoteName, out.RemoteOn = launch.RemoteName, r.RemoteOn()
	if incarnation != nil {
		i := *incarnation
		out.Incarnation = &i
	}
	return out
}

// lockSession serializes one catalogued durable session.
func (s *Service) lockSession(id string) (func(), error) {
	if !work.CanonicalID(id) {
		return nil, errors.New("home: canonical session UUID required")
	}
	s.mu.RLock()
	unlock := s.sessions.Lock(id)
	if s.closed {
		unlock()
		s.mu.RUnlock()
		return nil, errors.New("home: service closed")
	}
	return func() { unlock(); s.mu.RUnlock() }, nil
}

func atomicWrite(directory, name string, data []byte) error {
	return privatefs.Replace(directory, name, data)
}

// createExecution retains a new execution within the configured retention
// bounds. input supplies the first visit's restored bytes and runs only once
// the bounds admit another execution.
func (s *Service) createExecution(ctx context.Context, first session.Launch, owner string, input func() ([]byte, error)) (session.Record, error) {
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	s.reclaim()
	executions, size, err := s.coordinator.Retained()
	if err != nil {
		return session.Record{}, err
	}
	if executions >= maxRetainedExecutions {
		return session.Record{}, errors.New("home: execution retention count reached")
	}
	problem := retainedProblem(size+s.config.Local.MaxCheckpointBytes, s.config.Local.RetainedBytes)
	if problem == "" {
		problem = s.catalogProblem(0)
	}
	if problem != "" {
		return session.Record{}, rejectedError(problem + s.heldNote())
	}
	var refused *session.StartRefused
	if p, ok := s.placement(first.Placement).(session.StartAdmitter); ok {
		if err = p.AdmitStart(ctx); errors.As(err, &refused) {
			return session.Record{}, rejectedError("home: " + refused.Reason)
		} else if err != nil {
			return session.Record{}, err
		}
	}
	data, err := input()
	if err != nil {
		return session.Record{}, err
	}
	if p, ok := s.placement(first.Placement).(roomKeeper); ok {
		if err = p.RoomFor(int64(len(data))); errors.As(err, &refused) {
			return session.Record{}, rejectedError("home: " + refused.Reason + s.heldNote())
		} else if err != nil {
			return session.Record{}, err
		}
	}
	return s.coordinator.Create(first, data, owner)
}

// Start captures a stopped ordinary Git directory and starts a new execution
// whose first visit restores it in local Docker. The native UUID comes from the
// real process at its first stop; Start never fabricates one. A retry with the
// same operation and ignored-file selection continues the retained first visit.
//
// kind selects a configured local harness; empty selects the primary one. A
// session keeps its harness; another harness starts a separate session.
//
// harnessArgs are the user's own arguments for the stock harness, kept with
// this execution and passed to each of its visits.
func (s *Service) Start(ctx context.Context, id, operationID, path string, kind harness.NativeKind, includeIgnored, harnessArgs []string) (Status, error) {
	return s.StartWithLogin(ctx, id, operationID, path, kind, includeIgnored, harnessArgs, "")
}

// StartWithLogin is Start with a named login for a harness that signs in
// itself; empty uses harness.DefaultLogin (ADR 0049).
func (s *Service) StartWithLogin(ctx context.Context, id, operationID, path string, kind harness.NativeKind,
	includeIgnored, harnessArgs []string, login string) (Status, error) {
	return s.StartWithMaxDuration(ctx, id, operationID, path, kind, includeIgnored, harnessArgs, login, "", false)
}

// executionDeadline is the deadline of an execution starting now. choice is
// a run's or session's own maxDuration: "none", a positive Go duration, or
// empty for the home's maxDuration. It is the zero time for no deadline.
func (s *Service) executionDeadline(choice string) (time.Time, error) {
	d := s.duration
	if choice != "" {
		var err error
		if d, err = deadline.ParseMaxDuration(choice); err != nil {
			return time.Time{}, rejectedError("home: --max-duration " + err.Error())
		}
	}
	return deadline.After(time.Now(), d).Time().UTC(), nil
}

// StartWithMaxDuration is StartWithLogin with the session's choice of
// deadline (ADR 0056): "none" for no deadline, a positive Go duration, or
// empty for the home's maxDuration. The session keeps the choice for later
// resumes. controlled launches the harness for remote control, where that needs a
// launch of its own (harness.LaunchesRemote).
func (s *Service) StartWithMaxDuration(ctx context.Context, id, operationID, path string, kind harness.NativeKind,
	includeIgnored, harnessArgs []string, login, maxDuration string, controlled bool) (Status, error) {
	until, err := s.executionDeadline(maxDuration)
	if err != nil {
		return Status{}, err
	}
	if err = workspace.ValidateIgnoredPaths(includeIgnored); err != nil {
		return Status{}, err
	}
	if kind == "" {
		kind = s.config.Local.Harness
	}
	if err = harness.ValidateNativeArgs(kind, harnessArgs); err != nil {
		return Status{}, rejectedError("home: " + err.Error())
	}
	local, err := s.localFor(kind)
	if err != nil {
		return Status{}, err
	}
	if err = s.checkLogin(local, login); err != nil {
		return Status{}, err
	}
	if local.SignIn {
		// The session records its login, default included, so every visit
		// and move signs in with the same one.
		login = harness.LoginOrDefault(login)
	}
	if !work.CanonicalID(id) || !work.CanonicalID(operationID) || !filepath.IsAbs(path) {
		return Status{}, errors.New("home: UUIDs and absolute stopped workspace required")
	}
	if c, catalogErr := s.readCatalog(id); catalogErr == nil && c.Source != ReservedHome {
		return Status{}, rejectedError(fmt.Sprintf("home: start intent conflicts with retained launch; %s was "+
			"not created by start, see \"sproozi status %s\"", id, id))
	}
	r, err := s.coordinator.Inspect(id)
	if os.IsNotExist(err) {
		r, err = s.createWorkspaceExecution(ctx, id, operationID, path, local, includeIgnored, harnessArgs, login,
			harness.RemoteName(local.Harness, filepath.Base(path), id, controlled), until)
	}
	if err != nil {
		return Status{}, err
	}
	first := r.Operations[0].Launch
	if r.Session != "" || first.CheckpointDigest != "" {
		return Status{}, rejectedError(fmt.Sprintf("home: start intent conflicts with retained launch; %s was "+
			"not created by start, see \"sproozi status %s\"", id, id))
	}
	if first.Harness != kind {
		return Status{}, rejectedError(fmt.Sprintf("home: start intent conflicts with retained launch; %s was "+
			"started with harness %s: start a new session for %s", id, first.Harness, kind))
	}
	if first.OperationID != operationID || !slices.Equal(first.IncludeIgnored, includeIgnored) ||
		!slices.Equal(first.HarnessArgs, harnessArgs) || first.Login != login {
		// A new operation conflicts again; only the retained one continues it.
		return Status{}, rejectedError(fmt.Sprintf("home: start intent conflicts with retained launch; %s was "+
			"started with operation %s: to continue it, repeat the original run command with --operation %s, "+
			"or run \"sproozi cancel %s\" to stop and discard it now", id, first.OperationID, first.OperationID, id))
	}
	// Catalogue the session before its first visit starts, so stop, cancel
	// and resume address it like any other home session.
	if err = s.catalogStarted(r, maxDuration, filepath.Base(path)); err != nil {
		return Status{}, err
	}
	status, err := s.startFirstVisit(ctx, r)
	if errors.Is(err, session.ErrStartEnded) {
		// The deadline, or the placement's refusal, ended the first visit:
		// the session keeps the workspace it started from, and resume
		// continues it.
		unlock, lockErr := s.lockSession(id)
		if lockErr != nil {
			return Status{}, lockErr
		}
		defer unlock()
		return status, errors.Join(err, s.retireSettledSession(id))
	}
	return status, err
}

// catalogStarted records a session created by start in the home catalogue,
// once. Its first execution shares the session UUID. A started execution that
// is already idle (catalogued late, after an interruption, or ended by its
// deadline before it started) is recorded as stopped, ready to resume.
func (s *Service) catalogStarted(r session.Record, maxDuration, repository string) error {
	unlock, err := s.lockSession(r.ID)
	if err != nil {
		return err
	}
	defer unlock()
	return s.catalogStartedLocked(r, maxDuration, repository)
}

// catalogStartedLocked is catalogStarted for a caller holding the session lock.
// maxDuration is the session's own choice of deadline, kept for resumes, and
// repository the name of its repository's directory, when known.
func (s *Service) catalogStartedLocked(r session.Record, maxDuration, repository string) error {
	existing, err := s.readCatalog(r.ID)
	if err == nil {
		if existing.Source != ReservedHome {
			return errors.New("home: session UUID belongs to an imported session")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	first := r.Operations[0].Launch
	c := localSession{Version: 1, ID: r.ID, Source: ReservedHome, Operation: first.OperationID, Claimed: true,
		Original: work.Export{ID: r.ID, Harness: r.Harness, OperationID: first.OperationID, Claimed: true},
		Current:  r.ID, Executions: []string{r.ID}, MaxDuration: maxDuration,
		Repository: repository}
	if derive(nil, &r, s.coordinator.PastDeadline).stopped() {
		if c.Committed, err = s.settledStop(c, r); err != nil {
			return err
		}
		c.Current = ""
	}
	return s.saveStopped(c, c.Committed.Checkpoint, c.Committed.CheckpointDigest)
}

func (s *Service) createWorkspaceExecution(ctx context.Context, id, operationID, path string, local runtimedocker.PlacementConfig, includeIgnored, harnessArgs []string, login, remoteName string, until time.Time) (session.Record, error) {
	first := session.Launch{Harness: local.Harness, ExecutionID: id, OperationID: operationID,
		AllocationID: uuid.NewString(), Epoch: 1, Placement: local.Name,
		InstructionDigest: local.InstructionDigest, IncludeIgnored: slices.Clone(includeIgnored),
		HarnessArgs: slices.Clone(harnessArgs), Login: login,
		RemoteName: remoteName, Deadline: until, Allowances: maps.Clone(s.config.Allowances)}
	return s.createExecution(ctx, first, "", func() ([]byte, error) {
		data, err := checkpoint.CaptureLocal(ctx, path, includeIgnored, startRoom(local), local.MaxCheckpointBytes)
		if err != nil && ctx.Err() == nil {
			// Nothing is recorded yet, so repeating the request cannot help.
			return nil, rejectedError(workspaceProblem(path, err, local))
		}
		return data, err
	})
}

// repositoryAbove is the nearest directory above path that holds .git, or "".
func repositoryAbove(path string) string {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
	}
	return ""
}

// WorkspaceProblem explains why a workspace at path cannot be captured and
// what would let it, as a local run does. Its sizes are explained by the caller:
// they are bounded by another machine's settings.
func WorkspaceProblem(path string, err error) string {
	return workspaceProblem(path, err, runtimedocker.PlacementConfig{})
}

// startRoom is what a run's starting workspace may hold: the volume it is restored to,
// or, for a placement that names none, its file bound.
func startRoom(local runtimedocker.PlacementConfig) int64 {
	if local.VolumeBytes > 0 {
		return local.VolumeBytes
	}
	return local.MaxCheckpointBytes
}

// workspaceProblem explains why start cannot capture a workspace and what
// would let it. Its sizes are bounded as a save's are: what it holds by
// local.volumeBytes, its packed file by local.maxCheckpointBytes.
func workspaceProblem(path string, err error, local runtimedocker.PlacementConfig) string {
	if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
		return fmt.Sprintf("workspace: %s does not exist; run it on the top-level directory of a Git repository", path)
	}
	switch {
	case errors.Is(err, workspace.ErrNotRepository):
		if top := repositoryAbove(path); top != "" {
			return fmt.Sprintf("%v; %s is inside the repository at %s; try: sproozi run %s", err, path, top, top)
		}
		return fmt.Sprintf("%v; %s must be the top-level directory of a Git repository, holding its .git directory "+
			"(linked worktrees and submodules are unsupported)", err, path)
	case errors.Is(err, workspace.ErrUnbornRepository):
		return fmt.Sprintf("%v; make a first commit in %s, then run again", err, path)
	case errors.Is(err, workspace.ErrByteLimit) && local.VolumeBytes > 0 && local.VolumeBytes < maxVolume:
		return fmt.Sprintf("%v; local.volumeBytes is %.1f MiB: while no session runs, raise it in home's config.json, "+
			"up to 4 GiB, then run sproozi service stop and sproozi service start", err, float64(local.VolumeBytes)/(1<<20))
	case errors.Is(err, workspace.ErrByteLimit):
		return fmt.Sprintf("%v; that is more than a session's workspace can hold: leave large files out of the "+
			"repository, or out of --include-ignored", err)
	case errors.Is(err, checkpoint.ErrPackedTooLarge) && local.MaxCheckpointBytes < MaxCheckpointBytes:
		return fmt.Sprintf("the workspace packs to more than a saved session's file may be; local.maxCheckpointBytes "+
			"is %.1f MiB: raise it in home's config.json, up to %d MiB, keeping local.retainedBytes at least twice "+
			"it, then restart the service", float64(local.MaxCheckpointBytes)/(1<<20), MaxCheckpointBytes>>20)
	case errors.Is(err, checkpoint.ErrPackedTooLarge):
		return fmt.Sprintf("the workspace packs to more than %d MiB, the most a saved session's file can be: leave "+
			"large files that don't compress, such as archives or builds, out of the repository", MaxCheckpointBytes>>20)
	}
	return err.Error()
}

// startFirstVisit prepares and activates a retained first visit that has not
// started yet, after checking current Project approval.
func (s *Service) startFirstVisit(ctx context.Context, r session.Record) (Status, error) {
	if r.Abandoned(r.Operations[0].ID) {
		return executionStatus(r), s.coordinator.StartEnded(r)
	}
	if r.PendingOperation != r.Operations[0].ID || r.CancelOperation != "" {
		return executionStatus(r), nil
	}
	if err := s.executionProjectApproval(r); err != nil {
		return Status{}, err
	}
	r, err := s.coordinator.Recover(ctx, r.ID)
	if err != nil {
		return Status{}, err
	}
	return executionStatus(r), nil
}

// moveDestinationProblem rejects a destination that names no known
// placement, with the commands that choose one; placement names are internal.
func (s *Service) moveDestinationProblem(destination string) error {
	if s.placement(destination) != nil {
		return nil
	}
	return rejectedError(fmt.Sprintf("home: this service cannot move a session to %q; run "+
		"\"sproozi move ID --local\" to bring it to this machine, or \"sproozi move ID --cluster\" "+
		"(add --context for another cluster)", destination))
}

func (s *Service) moveExecution(ctx context.Context, id, operationID, destination string, with mover) (Status, error) {
	if !work.CanonicalID(operationID) {
		return Status{}, fmt.Errorf("home: move operation %q is not a canonical UUID", operationID)
	}
	if err := s.moveDestinationProblem(destination); err != nil {
		return Status{}, err
	}
	r, err := s.coordinator.Inspect(id)
	if err != nil {
		return Status{}, err
	}
	destination = s.localDestination(r, destination)
	if err = s.remoteMoveProblem(r, destination); err != nil {
		return Status{}, err
	}
	if err = s.executionProjectApproval(r); err != nil {
		return Status{}, err
	}
	r, err = with(ctx, id, operationID, destination)
	return executionStatus(r), err
}

// remoteMoveProblem refuses moving to a remote placement an execution that
// carries harness arguments, which only local Docker visits apply, or a
// stopped one that kept no conversation, which can only start again from its
// workspace here.
func (s *Service) remoteMoveProblem(r session.Record, destination string) error {
	for _, stack := range s.stacks {
		if stack.config.Name == destination {
			return nil
		}
	}
	switch {
	case len(r.HarnessArgs) != 0:
		return rejectedError(fmt.Sprintf("home: %s was started with harness arguments, which apply only at home; "+
			"it cannot move to %s", r.ID, destination))
	case r.Active == nil && r.Checkpoint.Path == "":
		return rejectedError(fmt.Sprintf("home: %s has no saved conversation yet; finish a turn before moving it to %s, "+
			"or continue it at home", r.ID, destination))
	}
	return nil
}

// localDestination maps any local placement name to the local placement of
// the execution's own harness, so "move --to local" returns every session to
// home Docker. Remote names are unchanged.
func (s *Service) localDestination(r session.Record, destination string) string {
	if len(r.Operations) == 0 {
		return destination
	}
	for _, stack := range s.stacks {
		if stack.config.Name == destination {
			if local, err := s.localFor(r.Operations[0].Launch.Harness); err == nil {
				return local.Name
			}
		}
	}
	return destination
}

func (s *Service) recoverExecution(ctx context.Context, id string) (Status, error) {
	r, err := s.coordinator.Inspect(id)
	if err != nil {
		return Status{}, err
	}
	if recoveryActivates(r) {
		if err = s.executionProjectApproval(r); err != nil {
			return Status{}, err
		}
	}
	r, err = s.coordinator.Recover(ctx, id)
	if err != nil {
		return Status{}, err
	}
	return executionStatus(r), nil
}

func (s *Service) attachExecution(ctx context.Context, id string, input io.Reader, output io.Writer) error {
	r, err := s.coordinator.Inspect(id)
	if err != nil {
		return err
	}
	if r.Active == nil || r.Phase != session.PhaseActive {
		return errors.New("home: native attachment is unavailable")
	}
	terminal, ok := s.placement(r.Active.Launch.Placement).(session.TerminalPlacement)
	if !ok {
		return errors.New("home: native attachment is unavailable")
	}
	return terminal.Attach(ctx, r.Active.Launch, r.Active.Incarnation, input, output)
}

// Remote switches a running session's remote control on or off, or asks again
// whether it is on, wherever its visit runs.
func (s *Service) Remote(ctx context.Context, id string, order session.RemoteOrder, command string) (harness.RemoteStatus, error) {
	if order.Closes() {
		return s.closeRemote(ctx, id, order, command)
	}
	if err := s.attachProblem(ctx, id); err != nil {
		return harness.RemoteStatus{}, err
	}
	execution, _, err := s.resolveSession(id, ActionAttach)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	r, err := s.coordinator.Inspect(execution)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	if r.Active == nil || r.Phase != session.PhaseActive {
		return harness.RemoteStatus{}, errors.New("home: the session is not running")
	}
	controller, ok := s.placement(r.Active.Launch.Placement).(session.RemoteController)
	if !ok {
		return harness.RemoteStatus{}, errors.New("home: remote control is unavailable where the session runs")
	}
	return s.coordinator.SwitchRemote(ctx, controller, r.Active.Launch, r.Active.Incarnation, order, command)
}

// modelDrainTimeout bounds how long Close waits for model calls to settle.
const modelDrainTimeout = 10 * time.Second

func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		// Settle model calls while the ledger is still open; a call left
		// unsettled is recovered from the ledger later.
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), modelDrainTimeout)
		_ = s.drain.Shutdown(drainCtx)
		cancelDrain()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		for _, stack := range s.stacks {
			if stack.server != nil {
				s.closeError = errors.Join(s.closeError, stack.server.Close())
			}
		}
		if s.coordinator != nil {
			s.closeError = errors.Join(s.closeError, s.coordinator.Close())
		}
		for _, stack := range s.stacks {
			if stack.placement != nil {
				s.closeError = errors.Join(s.closeError, stack.placement.Close())
			}
		}
		for _, remote := range s.remotes {
			remote.Close()
		}
		for _, source := range s.workSources {
			if closer, ok := source.(io.Closer); ok {
				s.closeError = errors.Join(s.closeError, closer.Close())
			}
		}
		for _, stack := range s.stacks {
			if stack.owner != nil {
				s.closeError = errors.Join(s.closeError, stack.owner.Close())
			}
		}
		if s.sweepStop != nil {
			close(s.sweepStop)
		}
		if s.ledger != nil {
			s.closeError = errors.Join(s.closeError, s.ledger.Close())
		}
	})
	return s.closeError
}

// ledgerSweepInterval is how often home recovers expired reservation leases.
const ledgerSweepInterval = time.Minute

// sweepLedger settles expired reservation leases, which a daemon that
// stopped without settling its model calls leaves behind.
func (s *Service) sweepLedger() {
	legacy := !s.legacySwept.Load()
	if err := s.ledger.Sweep(time.Now(), legacy); err != nil {
		_, _ = fmt.Fprintln(s.log, "Failed to recover expired budget reservations:", err)
		return
	}
	if legacy {
		s.legacySwept.Store(true)
	}
}

func (s *Service) sweepLedgerPeriodically() {
	ticker := time.NewTicker(ledgerSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.sweepStop:
			return
		case <-ticker.C:
			s.sweepLedger()
		}
	}
}

// checkLogin accepts a named login only for a harness that signs in itself,
// and only one set up with sproozi init, naming the ones that are.
func (s *Service) checkLogin(local runtimedocker.PlacementConfig, login string) error {
	if login == "" || login == harness.DefaultLogin {
		return nil
	}
	if err := harness.ValidateLogin(login); err != nil {
		return rejectedError("home: " + err.Error())
	}
	if !local.SignIn {
		return rejectedError(fmt.Sprintf("home: --login applies to a harness that signs in itself; %s uses a "+
			"credential the gateway holds", local.Harness))
	}
	known := append([]string{harness.DefaultLogin}, s.config.Logins[local.Harness]...)
	if !slices.Contains(known, login) {
		return rejectedError(fmt.Sprintf("home: %s has no login %q; its logins are %s. Set one up with "+
			"\"sproozi init --harness %s --sign-in --login %s\"", local.Harness, login, strings.Join(known, ", "),
			local.Harness, login))
	}
	return nil
}
