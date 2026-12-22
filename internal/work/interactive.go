package work

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/project"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/google/uuid"
)

// uploadSuffix names an uploaded workspace the catalogue keeps until the
// coordinator retains it as the first visit's input.
const uploadSuffix = ".workspace"

// exitWatchInterval is how often the exit sweep looks for interactive
// sessions whose harness ended on its own. It is slower than home's five
// seconds: each check of an active session reads its registration, Run and
// Pod from the Kubernetes API.
const exitWatchInterval = 15 * time.Second

// exitCheckTimeout bounds one session's exit check, so one slow placement
// call cannot hold up the sweep.
const exitCheckTimeout = 30 * time.Second

// pendingProblem explains a stop that is still waiting: what for, and what its
// person can do.
func pendingProblem(err error) string {
	waiting := "the agent's current turn to finish"
	if pending, ok := errors.AsType[*harness.NativeTurnPending](err); ok {
		waiting = pending.Waiting
	}
	return "the stop waits for " + waiting + "; run stop again to keep waiting, or cancel to force-stop and discard the session"
}

// interactive reads id's version 2 record of an interactive session the
// caller may act on. A task, or a version 1 record, takes no interactive
// owner action.
func (o *Owner) interactive(id string) (record, error) {
	e, err := o.entry(id)
	if err != nil {
		return record{}, err
	}
	if err = o.access(e.association()); err != nil {
		return record{}, err
	}
	if e.legacy != nil || e.current.Intent.Mode != ModeInteractive {
		return record{}, &profile.Rejection{Code: profile.CodeUnsupported}
	}
	return *e.current, nil
}

// Stop stops an interactive session's current execution gracefully, after
// its current turn, and keeps its checkpoint. The operation is bound to that
// execution, so a replay repeats the same stop. A stop still waiting for the
// turn returns the session as stopping, with a problem that says so.
func (o *Owner) Stop(ctx context.Context, id, operation string) (View, error) {
	return o.stopInteractive(ctx, id, operation, o.config.Coordinator.Finalize)
}

// StopWhole is Stop for a person who can still act: when the save would leave out part
// of the workspace it begins no stop, and the returned session's LeavesOut names it.
func (o *Owner) StopWhole(ctx context.Context, id, operation string) (View, error) {
	return o.stopInteractive(ctx, id, operation, o.config.Coordinator.FinalizeWhole)
}

type finalize func(ctx context.Context, execution, operation string) (session.Record, error)

func (o *Owner) stopInteractive(ctx context.Context, id, operation string, end finalize) (View, error) {
	if !CanonicalID(operation) {
		return View{}, &profile.Rejection{Code: profile.CodeInvalid}
	}
	if _, err := o.interactive(id); err != nil {
		return View{}, err
	}
	return o.stop(ctx, id, operation, end)
}

// stop binds operation to the session's current execution and finalizes it
// through the coordinator.
func (o *Owner) stop(ctx context.Context, id, operation string, end finalize) (View, error) {
	unlock := o.jobs.Lock(id)
	r, err := o.read(id)
	if err != nil {
		unlock()
		return View{}, err
	}
	execution, err := o.bindStop(&r, operation)
	unlock()
	if err != nil {
		return View{}, err
	}
	o.interleaveAt(stepStopBound, id)
	_, err = end(ctx, execution, operation)
	refused := errors.Is(err, harness.ErrNativeDialogOpen)
	if bindErr := o.settleStopBinding(id, execution, operation, refused); bindErr != nil && !o.wasRemoved(id) {
		return View{}, errors.Join(err, bindErr)
	}
	if whole, ok := errors.AsType[*session.LeavesOut](err); ok {
		v, infoErr := o.Info(ctx, id)
		v.LeavesOut = &whole.Omitted
		return v, infoErr
	}
	switch {
	case refused:
		return View{}, &profile.Rejection{Code: profile.CodeDialogOpen}
	case errors.Is(err, harness.ErrNativeTurnPending):
		o.setProblem(id, pendingProblem(err))
		return o.Info(ctx, id)
	case errors.Is(err, session.ErrSessionCancelled):
		return View{}, &profile.Rejection{Code: profile.CodeConflict}
	case err != nil && o.wasRemoved(id):
		// Removed after the binding, which left the lock: its journal is gone.
		return View{}, &profile.Rejection{Code: profile.CodeInvalid}
	case err != nil:
		o.logf("Could not stop work session %s: %v", id, err)
		return View{}, err
	}
	o.setProblem(id, "")
	return o.Info(ctx, id)
}

// bindStop binds a stop operation to the session's current execution and
// saves the record; the caller holds the session's lock. A replay names the
// execution the operation was bound to. A session already stopped has
// nothing to stop: its execution is named without binding, so repeated
// stops never spend the session's operations, and finalizing it records
// nothing.
func (o *Owner) bindStop(r *record, operation string) (string, error) {
	if r.Transfer != "" || operation == r.Intent.RequestID {
		return "", &profile.Rejection{Code: profile.CodeConflict}
	}
	if bound, ok := r.Operations[operation]; ok {
		if bound.Action != actionStop {
			return "", &profile.Rejection{Code: profile.CodeConflict}
		}
		return bound.Execution, nil
	}
	rec, err := o.config.Coordinator.Inspect(r.Current)
	if os.IsNotExist(err) || err == nil && rec.Phase.Starting() {
		// Nothing runs yet: cancel the session instead.
		return "", &profile.Rejection{Code: profile.CodeConflict}
	} else if err != nil {
		return "", err
	}
	if rec.Phase == session.PhaseIdle {
		return r.Current, nil
	}
	if len(r.Operations) >= maxOperations {
		return "", &profile.Rejection{Code: profile.CodeOperationsFull}
	}
	if r.Operations == nil {
		r.Operations = map[string]boundOperation{}
	}
	r.Operations[operation] = boundOperation{Action: actionStop, Execution: r.Current}
	return r.Current, o.save(*r)
}

// settleStopBinding makes the record agree with the journal after a request of
// operation: a stop the coordinator recorded stays bound to its execution, and
// a refused one that began nothing is free again. Another request of the same
// operation may have had the other outcome meanwhile.
func (o *Owner) settleStopBinding(id, execution, operation string, refused bool) error {
	unlock := o.jobs.Lock(id)
	defer unlock()
	r, err := o.read(id)
	if err != nil {
		return err
	}
	rec, err := o.config.Coordinator.Inspect(execution)
	if err != nil {
		return err
	}
	recorded := slices.ContainsFunc(rec.Operations, func(op session.Operation) bool { return op.ID == operation })
	_, bound := r.Operations[operation]
	switch {
	case recorded && !bound:
		if r.Operations == nil {
			r.Operations = map[string]boundOperation{}
		}
		r.Operations[operation] = boundOperation{Action: actionStop, Execution: execution}
	case !recorded && bound && refused:
		delete(r.Operations, operation)
	default:
		return nil
	}
	return o.save(r)
}

// setProblem records the owner's latest problem with the session, or clears it.
func (o *Owner) setProblem(id, problem string) {
	unlock := o.jobs.Lock(id)
	defer unlock()
	if r, err := o.read(id); err == nil && r.Problem != problem {
		r.Problem = problem
		if err = o.save(r); err != nil {
			o.logf("Could not record work session %s: %v", id, err)
		}
	}
}

// Resume starts a new execution of a stopped interactive session, from its
// last checkpoint, or from the workspace it started from when it stopped
// with no conversation. The execution has its own deadline, from
// maxDuration (empty takes the submission's choice) within the executor's
// cap, and the full allowance. The operation is bound to that execution: a
// replay, also after a restart, returns it and never starts another. A
// session that is running, cancelled, being pulled or pulled is refused.
func (o *Owner) Resume(ctx context.Context, id, operation, maxDuration string) (View, error) {
	return o.ResumeRemote(ctx, id, operation, maxDuration, false)
}

// ResumeRemote is Resume, which with remote launches the harness for remote
// control, where that needs a launch of its own (harness.LaunchesRemote). It
// holds for this execution only.
func (o *Owner) ResumeRemote(ctx context.Context, id, operation, maxDuration string, remote bool) (View, error) {
	if !CanonicalID(operation) {
		return View{}, &profile.Rejection{Code: profile.CodeInvalid}
	}
	if _, err := o.interactive(id); err != nil {
		return View{}, err
	}
	unlock := o.jobs.Lock(id)
	defer unlock()
	r, err := o.read(id)
	if err != nil {
		return View{}, err
	}
	if r.Transfer != "" || operation == r.Intent.RequestID {
		return View{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if bound, ok := r.Operations[operation]; ok {
		if bound.Action != actionResume || bound.Execution != r.Current {
			return View{}, &profile.Rejection{Code: profile.CodeConflict}
		}
		o.wake(id)
		return o.entryView(entry{current: &r})
	}
	if o.bindingChanged(r) != "" {
		// Its view's problem says why, and that a pull continues it.
		return View{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	rec, err := o.execution(r)
	if err != nil {
		return View{}, err
	}
	if rec == nil || rec.Phase != session.PhaseIdle {
		return View{}, &profile.Rejection{Code: profile.CodeConflict}
	}
	if len(r.Executions) >= maxExecutions {
		return View{}, &profile.Rejection{Code: profile.CodeExecutionsFull}
	}
	if len(r.Operations) >= maxOperations {
		return View{}, &profile.Rejection{Code: profile.CodeOperationsFull}
	}
	execution, err := o.resumedExecution(r, *rec, operation, cmp.Or(maxDuration, r.DeadlineChoice), remote)
	if err != nil {
		return View{}, err
	}
	r.Executions = append(r.Executions, execution.ID)
	r.Current, r.Problem = execution.ID, ""
	if r.Operations == nil {
		r.Operations = map[string]boundOperation{}
	}
	r.Operations[operation] = boundOperation{Action: actionResume, Execution: execution.ID}
	if err = o.save(r); err != nil {
		return View{}, err
	}
	// A driver still finishing the stopped execution must start this one.
	o.wake(id)
	return o.view(r, &execution), nil
}

// resumedExecution gives the coordinator the new execution of resume
// operation. Its ID is derived from the session and operation, so a resume
// interrupted after Create adopts the execution it created.
func (o *Owner) resumedExecution(r record, last session.Record, operation, choice string, remote bool) (session.Record, error) {
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(r.ID+"/resume/"+operation)).String()
	if existing, err := o.config.Coordinator.Inspect(id); err == nil {
		if existing.Session != r.ID || existing.Operations[0].ID != operation {
			return session.Record{}, &profile.Rejection{Code: profile.CodeConflict}
		}
		return existing, nil
	} else if !os.IsNotExist(err) {
		return session.Record{}, err
	}
	// A new execution will commit another checkpoint: admit it as a
	// submission is admitted (admitRetention). An adopted one above was
	// admitted before it was created.
	o.retention.Lock()
	defer o.retention.Unlock()
	if err := o.admitRetention(false); err != nil {
		return session.Record{}, err
	}
	_, until, err := o.taskDeadline(CallerHome, choice, time.Now())
	if err != nil {
		return session.Record{}, err
	}
	allowances, err := o.allowances(r.Association)
	if err != nil {
		return session.Record{}, err
	}
	first := session.Launch{Harness: r.First.Harness, ExecutionID: id, OperationID: operation,
		AllocationID: uuid.NewString(), Epoch: 1, Placement: o.config.Placement,
		InstructionDigest: o.config.InstructionDigest, Login: r.First.Login, Deadline: until.Time().UTC(),
		Allowances: allowances, ProfileDigest: r.First.ProfileDigest, RemoteName: r.remoteName(remote)}
	var input []byte
	if last.Checkpoint.Path != "" {
		if input, err = o.config.Coordinator.Checkpoint(last.ID); err != nil {
			return session.Record{}, err
		}
		first.ThreadID, first.CheckpointDigest = last.ThreadID, last.Checkpoint.Metadata.SHA256
	} else if input, err = o.config.Coordinator.Workspace(last.ID); err != nil {
		// Stopped with no conversation: start one again from its workspace.
		return session.Record{}, err
	}
	return o.config.Coordinator.Create(first, input, r.ID)
}

// allowances is a new execution's full allowance: the executor's, narrowed
// to the session's project, which must still admit this installation.
func (o *Owner) allowances(a project.Association) (map[string]session.Allowance, error) {
	if !project.Member(o.config.Projects, a.Project, o.config.Principal) {
		return nil, &profile.Rejection{Code: profile.CodeDenied}
	}
	if a.Project == "" {
		return maps.Clone(o.config.Allowances), nil
	}
	return project.Narrow(o.config.Projects[a.Project].Capabilities, o.config.Allowances)
}

// recoverInteractive retries an interactive session's unsettled step now,
// once: a stop or cancellation the coordinator could not settle, or a start
// that failed. The executor never retries these by itself.
func (o *Owner) recoverInteractive(ctx context.Context, r record, v View) (View, error) {
	if r.Transfer != "" || v.Phase.Settled() || v.Phase == phaseActive {
		return v, nil
	}
	rec, err := o.execution(r)
	if err != nil {
		return View{}, err
	}
	o.interleaveAt(stepRecoverExecution, r.ID)
	if rec == nil || rec.CancelOperation == "" && rec.Phase.Starting() {
		o.wake(r.ID)
		return v, nil
	}
	if _, err = o.config.Coordinator.Recover(ctx, rec.ID); errors.Is(err, harness.ErrNativeTurnPending) {
		o.setProblem(r.ID, pendingProblem(err))
	} else if err != nil && o.wasRemoved(r.ID) {
		// Settled and removed since the execution was read: its journal is gone.
		return View{}, &profile.Rejection{Code: profile.CodeInvalid}
	} else if err != nil {
		return View{}, err
	} else {
		o.setProblem(r.ID, "")
	}
	return o.Info(ctx, r.ID)
}

// Attachment carries a native terminal's frames to an interactive session's
// active visit.
type Attachment struct {
	terminal    Terminal
	launch      session.Launch
	incarnation session.Incarnation
}

// Run attaches input and output, framed as the placement's terminal
// protocol, until either ends or the execution's deadline passes. Ending an
// attachment never stops the session.
func (a *Attachment) Run(ctx context.Context, input io.Reader, output io.Writer) error {
	ctx, cancel := deadline.At(a.launch.Deadline).Context(ctx)
	defer cancel()
	return a.terminal.Attach(ctx, a.launch, a.incarnation, input, output)
}

// Attach admits an attachment to an interactive session's active visit,
// which the executor finds in its own journal: the caller names the
// session, never a launch or incarnation, so a first visit that has no
// thread yet can be attached to. A session whose harness has exited is
// stopped, as the exit sweep would, and refused.
func (o *Owner) Attach(ctx context.Context, id string) (*Attachment, error) {
	active, err := o.activeVisit(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Attachment{terminal: o.config.Terminal, launch: active.Launch, incarnation: active.Incarnation}, nil
}

// Remote switches an interactive session's remote control on or off, or asks
// again whether it is on, on the visit an attachment would reach. Switching it
// off reaches any visit that runs.
func (o *Owner) Remote(ctx context.Context, id string, order session.RemoteOrder, command string) (harness.RemoteStatus, error) {
	active, err := o.remoteVisit(ctx, id, order)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	if active == nil {
		return harness.RemoteStatus{State: harness.RemoteOff}, nil
	}
	return o.config.Coordinator.SwitchRemote(ctx, o.config.Terminal, active.Launch, active.Incarnation, order, command)
}

// remoteVisit is the visit that order is for, or nil when there is none left to
// undo something on.
func (o *Owner) remoteVisit(ctx context.Context, id string, order session.RemoteOrder) (*session.Visit, error) {
	if !order.Closes() {
		return o.activeVisit(ctx, id)
	}
	r, err := o.interactive(id)
	if err != nil {
		return nil, err
	}
	rec, err := o.execution(r)
	if err != nil {
		return nil, err
	}
	if rec != nil && rec.Active != nil {
		return rec.Active, nil
	}
	if order == session.RemoteUndo {
		return nil, nil
	}
	return nil, &profile.Rejection{Code: profile.CodeConflict}
}

// activeVisit is the active visit of an interactive session that takes input.
func (o *Owner) activeVisit(ctx context.Context, id string) (*session.Visit, error) {
	r, err := o.interactive(id)
	if err != nil {
		return nil, err
	}
	if r.Transfer != "" {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	if stopped, err := o.settleExit(ctx, id); err != nil {
		return nil, err
	} else if stopped {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	if o.bindingChanged(r) != "" {
		// A visit started under another binding takes no more input.
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	rec, err := o.execution(r)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.Phase != session.PhaseActive || rec.Active == nil {
		return nil, &profile.Rejection{Code: profile.CodeConflict}
	}
	return rec.Active, nil
}

// watchExits stops, through the ordinary stop, every active interactive
// session whose harness exited on its own, so its status shows the exit
// instead of staying active, and its usage is finalized. Tasks need no
// sweep: their driver stops them.
func (o *Owner) watchExits(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(o.config.exitInterval, exitWatchInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		ids, err := o.ids()
		if err != nil {
			continue
		}
		for _, id := range ids {
			// Each in its own goroutine: a session past its deadline has
			// minutes to be saved, whatever the others' stops take.
			if _, running := o.exitChecks.LoadOrStore(id, struct{}{}); running {
				continue
			}
			o.wg.Go(func() {
				defer o.exitChecks.Delete(id)
				if _, err := o.settleExit(ctx, id); err != nil && ctx.Err() == nil {
					o.logf("Could not stop exited work session %s: %v", id, err)
				}
			})
		}
	}
}

// settleExit stops an interactive session whose current active visit's
// harness exited on its own, or repeats its unfinished stop once its deadline
// has passed. It reports whether it did.
func (o *Owner) settleExit(ctx context.Context, id string) (bool, error) {
	r, err := o.read(id)
	if err != nil || r.Intent.Mode != ModeInteractive || r.Transfer != "" {
		return false, nil
	}
	o.interleaveAt(stepExitRead, id)
	rec, err := o.execution(r)
	if err != nil && o.wasRemoved(id) {
		// Removed since the read: nothing exited.
		return false, nil
	}
	if err == nil && rec != nil && o.lateStops.Due(*rec, time.Now()) {
		return o.repeatStop(ctx, id, rec.ID)
	}
	if err != nil || rec == nil || rec.Phase != session.PhaseActive || rec.Active == nil || o.config.Terminal == nil {
		return false, err
	}
	check, cancel := context.WithTimeout(ctx, exitCheckTimeout)
	exited, err := o.config.Terminal.Exited(check, rec.Active.Launch, rec.Active.Incarnation)
	cancel()
	if err != nil || !exited {
		return false, err
	}
	// The check's bound is not the stop's: saving takes as long as a stop does.
	ctx, cancel = context.WithTimeout(ctx, profile.StopBound)
	defer cancel()
	_, err = o.stop(ctx, id, derivedOperation(rec.ID, "exited"), o.config.Coordinator.Finalize)
	return err == nil, err
}

// repeatStop repeats a stop that had not finished by the session's deadline.
func (o *Owner) repeatStop(ctx context.Context, id, execution string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, profile.StopBound)
	defer cancel()
	if _, err := o.config.Coordinator.Recover(ctx, execution); err != nil {
		return false, err
	}
	o.setProblem(id, "")
	return true, nil
}

// validateUpload checks an uploaded workspace as the placement checks a
// moved one before anything is kept: the archive's entries and manifest,
// and then a complete restore in private scratch space, which verifies
// every Git object, the index and each file and installs no configuration,
// hooks or credentials. Symbolic links, special files, oversize content
// and malformed archives are refused.
func (o *Owner) validateUpload(ctx context.Context, data []byte) error {
	limit := o.config.MaxCheckpointBytes
	if meta, err := checkpoint.Inspect(data, limit); err != nil || !(session.Launch{}).StartsFrom(meta) {
		return &profile.Rejection{Code: profile.CodeInvalid}
	}
	from, err := checkpoint.NewReader(bytes.NewReader(data), limit)
	if err != nil {
		return &profile.Rejection{Code: profile.CodeInvalid}
	}
	defer from.Close()
	dir, err := privatefs.TempDir(o.config.Directory, ".sproozi-upload-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err = os.Chmod(dir, 0o700); err != nil {
		return err
	}
	// The archive came from a client: Restore bounds its bytes, and this
	// deadline bounds Git's time on it.
	ctx, cancel := context.WithTimeout(ctx, revisionTimeout)
	defer cancel()
	if err = from.Restore(ctx, o.config.Harness, filepath.Join(dir, "session"), ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		o.logf("Refused an uploaded workspace: %v", err)
		return &profile.Rejection{Code: profile.CodeInvalid}
	}
	return nil
}

// keptUpload reads the uploaded workspace a session starts from.
func (o *Owner) keptUpload(r record) ([]byte, error) {
	data, err := privatefs.ReadFile(o.path(r.ID, uploadSuffix), o.config.MaxCheckpointBytes)
	if os.IsNotExist(err) {
		return nil, errors.New("work: the uploaded workspace is no longer kept; cancel this session and submit again")
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if "sha256:"+hex.EncodeToString(sum[:]) != r.Intent.WorkspaceDigest {
		return nil, errors.New("work: the kept upload changed")
	}
	return data, nil
}

func (o *Owner) removeUpload(id string) {
	if err := os.Remove(o.path(id, uploadSuffix)); err != nil && !os.IsNotExist(err) {
		o.logf("Could not remove the upload of work session %s: %v", id, err)
	}
}

// removeKeptUploads removes uploads nothing needs any more: those of a
// session the coordinator received or that is settled, and those of a
// submission that was never recorded.
func (o *Owner) removeKeptUploads() {
	entries, err := os.ReadDir(o.config.Directory)
	if err != nil {
		return
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), uploadSuffix)
		if !ok || !CanonicalID(id) {
			continue
		}
		r, err := o.read(id)
		if err == nil && r.Transfer == "" && r.CancelOperation == "" {
			if _, err = o.config.Coordinator.Inspect(r.Current); os.IsNotExist(err) {
				continue
			}
		} else if err != nil && !os.IsNotExist(err) && !o.wasRemoved(id) {
			// A removed session's upload goes; read answers it invalid.
			continue
		}
		o.removeUpload(id)
	}
}
