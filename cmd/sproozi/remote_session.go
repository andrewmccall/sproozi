package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
	"golang.org/x/term"
)

// This file runs interactive sessions a cluster's remote executor owns: the
// executor starts, stops, resumes and attaches them; this machine keeps
// nothing (ADR 0057).

// clusterFlag selects the default cluster.
const clusterFlag = "--cluster"

// Phases of a cluster's session, as the coordinator names them.
var (
	phaseRunning      = string(session.PhaseActive)
	phaseStarting     = string(session.PhasePreparing)
	phaseActivating   = string(session.PhaseActivating)
	phaseStopping     = string(session.PhaseStopping)
	phaseUnknownStop  = string(session.PhaseUnknownStop)
	phaseUnknownUsage = string(session.PhaseUnknownUsage)
	phaseCancelling   = string(session.PhaseCancelling)
)

// remoteStartPoll is how often attach checks whether a starting session runs.
var remoteStartPoll = 2 * time.Second

// remoteStopRetry is how long stop pauses before asking again while the
// agent's current turn runs.
var remoteStopRetry = 2 * time.Second

// remoteFlags are the flags that reach this command's cluster again, for the
// commands output suggests: --context and --namespace as given, otherwise
// --cluster.
func (q *options) remoteFlags() string {
	var flags []string
	if q.context != "" {
		flags = append(flags, "--context", shellQuote(q.context))
	}
	if q.namespace != "" {
		flags = append(flags, "--namespace", shellQuote(q.namespace))
	}
	if len(flags) == 0 {
		return clusterFlag
	}
	return strings.Join(flags, " ")
}

// remoteCommand is a command for session id in this command's cluster.
func (q *options) remoteCommand(name, id string) string {
	return fmt.Sprintf("sproozi %s %s %s", name, shortID(id), q.remoteFlags())
}

// pullCommand brings session id from this command's cluster; pull takes no
// --cluster, since it always reaches a cluster.
func (q *options) pullCommand(id string) string {
	command := "sproozi pull " + shortID(id)
	if flags := q.remoteFlags(); flags != clusterFlag {
		command += " " + flags
	}
	return command
}

// captureUpload copies the Git repository at path as a local run does, within
// the executor's checkpoint limit, for an interactive session to start from.
func captureUpload(ctx context.Context, path string, includeIgnored []string, limit int64) ([]byte, error) {
	if limit < 1 {
		return nil, errors.New("the cluster executor did not report its checkpoint limit, so nothing " +
			"was uploaded; update the executor, or leave out PATH to start from the approved repository")
	}
	// What an upload holds is bounded by the cluster's workspace, which refuses one
	// larger than it, and its file by the executor's maxCheckpointBytes.
	data, err := checkpoint.CaptureLocal(ctx, path, includeIgnored, checkpoint.MaxRoom, limit)
	switch {
	case err == nil:
		return data, nil
	case ctx.Err() != nil:
		return nil, err
	case errors.Is(err, checkpoint.ErrPackedTooLarge):
		return nil, fmt.Errorf("the workspace packs to more than the %.1f MiB the cluster accepts (its "+
			"maxCheckpointBytes): ask its administrator to raise it, or leave out PATH to start from the "+
			"approved repository", float64(limit)/(1<<20))
	case errors.Is(err, workspace.ErrByteLimit):
		return nil, fmt.Errorf("%w; that is more than any session's workspace can hold: leave large files out "+
			"of the repository, or leave out PATH to start from the approved repository", err)
	}
	return nil, errors.New(home.WorkspaceProblem(path, err))
}

// startedRemote reports a session the cluster started or resumed and, unless
// --detach, attaches the terminal once it runs.
func (q *options) startedRemote(ctx context.Context, target remoteTarget, v work.View, verb string) error {
	attachNow := !q.detach && !q.remote
	noTerminal := attachNow && !term.IsTerminal(int(os.Stdin.Fd()))
	if noTerminal {
		// The session runs either way; only attaching needs a terminal.
		attachNow, q.detach = false, true
	}
	if q.json {
		if err := writeJSON(q.out, v); err != nil {
			return err
		}
	} else {
		line := fmt.Sprintf("%s session %s (%s) in cluster %s.", verb, v.ID, v.Harness, target.Name)
		if q.detach {
			line += fmt.Sprintf("\nConnect with: %s    Stop with: %s", q.remoteCommand(cmdAttach, v.ID),
				q.remoteCommand(cmdStop, v.ID))
		}
		if _, err := fmt.Fprintln(q.plain(), line); err != nil {
			return err
		}
	}
	if noTerminal {
		_, _ = fmt.Fprintf(plainStderr(), "Standard input is not a terminal, so this command did not attach; "+
			"run \"%s\" from a terminal\n", q.remoteCommand(cmdAttach, v.ID))
	}
	if q.remote {
		if err := q.waitActive(ctx, target, v.ID); err != nil {
			return err
		}
		return q.controlRemotely(ctx, q.clusterControlled(target, v))
	}
	if !attachNow {
		return nil
	}
	return q.attachRemote(ctx, target, v.ID)
}

// attachRemote connects the terminal to a cluster's interactive session once
// it runs.
func (q *options) attachRemote(ctx context.Context, target remoteTarget, id string) error {
	if err := q.waitActive(ctx, target, id); err != nil {
		return err
	}
	return attachTerminal(ctx, id, q.remoteFlags(), q.allowClipboard, q.remoteAttachment(target, id))
}

// waitActive waits while the session starts, and explains a session that is
// not running.
func (q *options) waitActive(ctx context.Context, target remoteTarget, id string) error {
	waiting := false
	for {
		v, err := target.Client.Info(ctx, id)
		if err != nil {
			return err
		}
		if v.Mode != work.ModeInteractive {
			return fmt.Errorf("session %s is a task, which runs without a terminal; see its progress and result "+
				"with \"%s\"", id, q.remoteCommand(cmdStatus, id))
		}
		switch string(v.Phase) {
		case phaseRunning:
			return nil
		case phaseStarting, phaseActivating:
			if strings.Contains(v.Problem, work.ProblemBindingChanged) {
				// It never starts under this executor's binding.
				return q.phaseProblem(v)
			}
		default:
			return q.phaseProblem(v)
		}
		if !waiting {
			waiting = true
			_, _ = fmt.Fprintf(plainStderr(), "Waiting for session %s to start in cluster %s; Ctrl-C stops waiting "+
				"and leaves it starting\n", shortID(id), target.Name)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting; session %s is still starting: attach later with \"%s\"", id,
				q.remoteCommand(cmdAttach, id))
		case <-time.After(remoteStartPoll):
		}
	}
}

// remoteAttachment attaches to a cluster's interactive session through its
// executor: the local terminal handling, over the executor's attachment.
func (q *options) remoteAttachment(target remoteTarget, id string) attachment {
	return func(ctx context.Context, input io.Reader, output io.Writer, sizes <-chan home.TerminalSize,
		attached func()) error {
		frames, write := io.Pipe()
		replies, err := target.Client.Attach(ctx, id, frames)
		if err != nil {
			_ = write.Close()
			return q.remoteActionError(ctx, target, id, cmdAttach, err)
		}
		attached()
		return home.AttachStream(ctx, id, q.remoteFlags(), &remoteStream{ReadCloser: replies, input: write},
			input, output, sizes)
	}
}

// remoteStream is an attachment to an executor: input frames go to the
// request body, output frames come from the response.
type remoteStream struct {
	io.ReadCloser
	input *io.PipeWriter
}

func (s *remoteStream) Write(p []byte) (int, error) { return s.input.Write(p) }
func (s *remoteStream) Close() error {
	_ = s.input.Close()
	return s.ReadCloser.Close()
}

// stopRemote stops a cluster's interactive session after the agent's
// current turn. While it waits it says what for, each time the executor
// reports another reason, and asks again with the same operation.
func (q *options) stopRemote(ctx context.Context, target remoteTarget) error {
	if q.operation == "" {
		q.operation = uuid.NewString()
	}
	// The executor answers a stop when it ends or after about two minutes of
	// waiting for the turn, so say why it waits after stopNoticeAfter, as a
	// local stop does (ADR 0035).
	n := &stopNotice{out: plainStderr(), text: stopNoticeText(shortID(q.id), q.remoteCommand(cmdCancel, q.id))}
	notify, finish := n.notify, n.finish
	timer := time.AfterFunc(stopNoticeAfter, notify)
	defer timer.Stop()
	// The executor says nothing until the save ends, so say at once how long it can take.
	_, _ = fmt.Fprintf(n.out, "Stopping session %s; saving its work can take up to about %d minutes.\n",
		shortID(q.id), int(checkpoint.StopBudget/time.Minute))
	dropped, reason := 0, ""
	for {
		v, err := target.Client.Stop(ctx, q.id, q.operation, q.anyway)
		// A dropped connection, such as a broken port-forward, leaves the
		// stop running on the executor; the next request reconnects. Only a
		// few in a row are taken for drops rather than an unreachable cluster.
		if lostConnection(err) && !timedOut(err) && ctx.Err() == nil {
			dropped++
		} else {
			dropped = 0
		}
		waiting := err == nil && string(v.Phase) == phaseStopping || timedOut(err) ||
			dropped > 0 && dropped <= remoteStopDrops
		if err != nil && !waiting {
			finish()
			return q.remoteActionError(ctx, target, q.id, cmdStop, err)
		}
		if !waiting && v.LeavesOut != nil {
			finish()
			return fmt.Errorf("%w\nThe session runs on as it was. Put this right in it (\"%s\") and stop again, "+
				"or save it without this: \"%s --anyway\"",
				&session.LeavesOut{Omitted: *v.LeavesOut}, q.remoteCommand(cmdAttach, q.id), q.remoteCommand(cmdStop, q.id))
		}
		if !waiting {
			finish()
			return q.printStopped(target.Name, v)
		}
		notify()
		if err == nil && v.Problem != "" && v.Problem != reason {
			reason = v.Problem
			_, _ = fmt.Fprintf(n.out, "Session %s is still stopping: %s\n", shortID(q.id), reason)
		}
		select {
		case <-ctx.Done():
			return &retryError{err: errors.New("interrupted while the stop waited for the agent's current turn"),
				id: q.id, operation: q.operation, remote: q.remoteFlags()}
		case <-time.After(remoteStopRetry):
		}
	}
}

// stopNotice prints a stop's waiting notice at most once, and never once the
// stop's result was decided: a timer that already fired cannot print after it.
type stopNotice struct {
	out  io.Writer
	text string

	mu                sync.Mutex
	noticed, finished bool
}

func (n *stopNotice) notify() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.noticed || n.finished {
		return
	}
	n.noticed = true
	_, _ = io.WriteString(n.out, n.text)
}

// finish ends the notice before the result is printed.
func (n *stopNotice) finish() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.finished = true
}

// remoteStopDrops is how many lost connections in a row stop retries.
const remoteStopDrops = 3

// lostConnection reports a request that never got the executor's answer:
// the connection failed, dropped or could not be opened.
func lostConnection(err error) bool {
	var remote *profile.RemoteError
	return errors.As(err, &remote) && remote.Transport != nil
}

// timedOut reports a request the executor did not answer in time, as a stop
// that waits for a long turn may be; the stop continues on the executor.
func timedOut(err error) bool {
	var remote *profile.RemoteError
	var timeout net.Error
	return errors.As(err, &remote) && remote.Transport != nil && errors.As(remote.Transport, &timeout) &&
		timeout.Timeout()
}

// printStopped reports a stopped session and its next commands.
func (q *options) printStopped(cluster string, v work.View) error {
	if q.json {
		return writeJSON(q.out, v)
	}
	text := fmt.Sprintf("Stopped session %s; its work is kept.", v.ID)
	if v.Phase == work.PhaseFailed && v.Exit.Failed() {
		text = fmt.Sprintf("Session %s had already stopped: its agent exited with code %d.%s", v.ID, v.Exit.Code,
			exitOutput(v.Exit))
	}
	text += savedText(v.Exit, v.CheckpointInfo) + chatsText(v.CheckpointInfo)
	text += fmt.Sprintf("\nContinue it in cluster %s with: %s    Bring it here with: %s", cluster,
		q.remoteCommand(cmdResume, v.ID), q.pullCommand(v.ID))
	_, err := fmt.Fprintln(q.plain(), text)
	return err
}

// resumeRemote starts a new execution of a cluster's stopped interactive
// session and attaches unless --detach. Each resume is a new operation.
func (q *options) resumeRemote(ctx context.Context, target remoteTarget) error {
	if q.operation == "" {
		q.operation = uuid.NewString()
	}
	if q.remote {
		known, err := target.Client.Info(ctx, q.id)
		if err != nil {
			return q.remoteActionError(ctx, target, q.id, cmdResume, err)
		}
		if err = q.refuseRemote(known.Harness); err != nil {
			return err
		}
	}
	if target.Admits != nil {
		return target.Admits
	}
	v, err := target.Client.Resume(ctx, q.id, q.operation, q.maxDuration, q.remote)
	if err != nil {
		return q.remoteActionError(ctx, target, q.id, cmdResume, err)
	}
	return q.startedRemote(ctx, target, v, "Resumed")
}

// removeRemote deletes a cluster's stopped, cancelled or pulled session and
// everything its executor keeps for it. Removing again is safe: the executor
// answers that a removed session is removed.
//
// The executor removes a pulled session only when the request says this
// machine holds its pull as finished, which it says only after
// pullFinishedHere checked this machine's service: once removed, the cluster
// can no longer answer a claim the service repeats.
func (q *options) removeRemote(ctx context.Context, target remoteTarget) error {
	if err := q.confirmRemoteRemoval(ctx, target); err != nil {
		return err
	}
	removal, err := target.Client.Remove(ctx, q.id, false)
	var remote *profile.RemoteError
	if errors.As(err, &remote) && remote.Code == profile.CodeConflict {
		v, infoErr := target.Client.Info(ctx, q.id)
		var denied *profile.RemoteError
		switch {
		case errors.As(infoErr, &denied) && denied.Code == profile.CodeDenied:
			// A revoked project's session hides its phase. Only a pull this
			// machine holds as finished may say so; the executor still
			// removes nothing but a pulled session with it.
			if q.pullFinishedHere(ctx, q.id) != nil {
				return err
			}
		case infoErr != nil:
			return err
		case v.Phase != work.PhasePulled:
			return q.removalConflict(ctx, target, v, err)
		default:
			if err = q.pullFinishedHere(ctx, v.ID); err != nil {
				return err
			}
		}
		removal, err = target.Client.Remove(ctx, q.id, true)
	}
	if err != nil {
		return q.removeError(target, err)
	}
	if q.json {
		return writeJSON(q.out, removal)
	}
	_, err = fmt.Fprintf(q.plain(), "Deleted session %s from cluster %s.\n", removal.ID, target.Name)
	return err
}

// pullFinishedHere checks that this machine's service holds session id as
// pulled, its claim recorded, and says what to do when it does not.
func (q *options) pullFinishedHere(ctx context.Context, id string) error {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	response, err := home.Call(callCtx, q.socket, home.Request{Action: home.ActionStatus, ID: id})
	switch {
	case errors.Is(err, home.ErrControlUnavailable):
		return fmt.Errorf("session %s was pulled from the cluster, and the Sproozi service on this machine is not "+
			"running, so this command cannot check that the pull finished here; start it with \"sproozi service "+
			"start\", then run \"%s\" again", id, q.remoteCommand(cmdRemove, id))
	case errors.Is(err, home.ErrUnknownSession):
		return fmt.Errorf("session %s was pulled from the cluster, but the Sproozi service on this machine does "+
			"not hold it, so the cluster's record cannot be removed from here: only a machine that still holds the "+
			"pulled session can remove it, so remove the cluster's record before the local one", id)
	case err != nil:
		return err
	case response.Status == nil || response.Status.Ownership != serviceOwnership:
		return fmt.Errorf("session %s is still being pulled to this machine; finish with \"sproozi pull %s\", "+
			"then remove it", id, shortID(id))
	}
	return nil
}

// removalConflict explains a removal the executor refused for the session's
// state v, in session.RemovalRefusal's words, with the commands that reach
// the cluster.
func (q *options) removalConflict(ctx context.Context, target remoteTarget, v work.View, err error) error {
	if problem := q.removalProblem(v); problem != nil {
		return problem
	}
	if problem := q.dependantProblem(ctx, target, v.ID); problem != nil {
		return problem
	}
	return err
}

// removeError explains a removal that failed for another reason than the
// session's state.
func (q *options) removeError(target remoteTarget, err error) error {
	var remote *profile.RemoteError
	if !errors.As(err, &remote) {
		return err
	}
	switch {
	case remote.Code == profile.CodeUnavailable && remote.Status == http.StatusNotFound:
		return fmt.Errorf("the cluster executor %s is older than \"sproozi rm --cluster\"; update the executor "+
			"(docs/reference/cluster-executors.md)", target.Name)
	case remote.Code == profile.CodeUnavailable:
		return fmt.Errorf("%w; the outcome is unknown: run \"%s\" again", err, q.remoteCommand(cmdRemove, q.id))
	}
	return err
}

// removalProblem says why a cluster's session cannot be removed in its
// phase, or nil when its phase allows it. A task takes no stop, so a running
// one is cancelled or left to finish. A task reads active while its turn
// runs and stopping while its answer is recorded; an executor older than
// that reads stopping for the whole turn.
func (q *options) removalProblem(v work.View) error {
	switch v.Phase {
	case work.PhaseRetained, work.PhaseFailed, work.PhasePulled, work.Phase(phaseCancelled):
		return nil
	case work.PhaseExporting:
		return fmt.Errorf("session %s is still being pulled; finish with \"%s\" before removing it", v.ID,
			q.pullCommand(v.ID))
	}
	if v.Mode != work.ModeInteractive && (string(v.Phase) == phaseRunning || string(v.Phase) == phaseStopping) {
		return fmt.Errorf("session %s is a task that is still running; wait for it to finish, or cancel it with "+
			"\"%s\", then remove it", v.ID, q.remoteCommand(cmdCancel, v.ID))
	}
	return errors.New(session.RemovalRefusal(v.ID, session.Phase(v.Phase), func(name string) string {
		return q.remoteCommand(name, v.ID)
	}))
}

// dependantProblem names a session that starts from id and has not started
// yet: the executor keeps id until it has.
func (q *options) dependantProblem(ctx context.Context, target remoteTarget, id string) error {
	views, err := target.Client.List(ctx, work.SessionQuery{})
	if err != nil {
		return nil
	}
	for _, v := range views {
		if v.WorkspaceFrom != nil && v.WorkspaceFrom.SessionID == id && string(v.Phase) == phaseStarting {
			return fmt.Errorf("session %s starts from session %s and has not started yet; wait for it to start, "+
				"or cancel it with \"%s\", then remove session %s", v.ID, id, q.remoteCommand(cmdCancel, v.ID), id)
		}
	}
	return nil
}

// remoteActionError explains a refused attach, stop or resume: an executor
// too old for it, a task, or a session in a phase that does not allow it.
// Only a request whose outcome is unknown names the operation to repeat.
func (q *options) remoteActionError(ctx context.Context, target remoteTarget, id, action string, err error) error {
	var remote *profile.RemoteError
	if !errors.As(err, &remote) {
		return err
	}
	switch {
	case remote.Code == profile.CodeUnavailable && remote.Status == http.StatusNotFound:
		// An executor older than interactive sessions has no such route.
		return fmt.Errorf("the cluster executor %s is older than \"sproozi %s --cluster\"; update the executor "+
			"(docs/reference/cluster-executors.md), or bring the session here with \"%s\"", target.Name, action,
			q.pullCommand(id))
	case remote.Code == profile.CodeUnsupported:
		return fmt.Errorf("session %s is a task, which stops by itself when it completes; see it with \"%s\", "+
			"or cancel it with \"%s\"", id, q.remoteCommand(cmdStatus, id), q.remoteCommand(cmdCancel, id))
	case remote.Code == profile.CodeDialogOpen:
		return fmt.Errorf("the stop was not started: the agent in session %s shows a dialog or a question, which only "+
			"you can end, and a stop pauses your input. The session runs on as it was: attach with \"%s\", close the "+
			"dialog or answer the question, and stop again. If you can't, \"%s\" ends the session and discards its work",
			id, q.remoteCommand(cmdAttach, id), q.remoteCommand(cmdCancel, id))
	case remote.Code == profile.CodeConflict:
		if v, infoErr := target.Client.Info(ctx, id); infoErr == nil {
			if problem := q.phaseProblem(v); problem != nil {
				return problem
			}
		}
		return err
	case remote.Code == profile.CodeUnavailable && q.operation != "" && action != cmdAttach:
		return &retryError{err: err, id: id, operation: q.operation, remote: q.remoteFlags()}
	}
	return err
}

// phaseProblem explains why a session in its phase cannot be attached to,
// stopped or resumed, naming the command that moves it on.
func (q *options) phaseProblem(v work.View) error {
	id := v.ID
	if strings.Contains(v.Problem, work.ProblemBindingChanged) {
		// The executor refuses what the phase would suggest; the problem
		// says how the session ends.
		if v.Phase == work.PhaseRetained || v.Phase == work.PhaseFailed {
			return fmt.Errorf("session %s cannot continue on this executor: %s (\"%s\", or \"%s\")", id, v.Problem,
				q.pullCommand(id), q.remoteCommand(cmdRemove, id))
		}
		return fmt.Errorf("session %s cannot continue on this executor: %s", id, v.Problem)
	}
	switch string(v.Phase) {
	case phaseStarting, phaseActivating:
		return fmt.Errorf("session %s is still starting; attach to it with \"%s\", or cancel it with \"%s\"", id,
			q.remoteCommand(cmdAttach, id), q.remoteCommand(cmdCancel, id))
	case phaseRunning:
		return fmt.Errorf("session %s is running; attach to it with \"%s\", or stop it with \"%s\" before "+
			"resuming", id, q.remoteCommand(cmdAttach, id), q.remoteCommand(cmdStop, id))
	case phaseStopping:
		return fmt.Errorf("session %s is still stopping; run \"%s\" to keep waiting, or \"%s\" to force-stop and discard it",
			id, q.remoteCommand(cmdStop, id), q.remoteCommand(cmdCancel, id))
	case phaseUnknownStop, phaseUnknownUsage, phaseCancelling:
		return fmt.Errorf("session %s has unfinished work (%s); run \"%s\" to finish it", id, v.Phase,
			q.remoteCommand(cmdRecover, id))
	case string(work.PhaseRetained):
		return fmt.Errorf("session %s is stopped; \"%s\" continues it", id, q.remoteCommand(cmdResume, id))
	case string(work.PhaseFailed):
		if v.Exit.Failed() {
			return fmt.Errorf("session %s stopped because its agent exited with code %d; see \"%s\", then \"%s\" "+
				"to continue it", id, v.Exit.Code, q.remoteCommand(cmdStatus, id), q.remoteCommand(cmdResume, id))
		}
		return fmt.Errorf("session %s failed; see \"%s\"", id, q.remoteCommand(cmdStatus, id))
	case phaseCancelled:
		return fmt.Errorf("session %s was cancelled, so it cannot be stopped or resumed; start new work with "+
			"\"sproozi run --cluster\"", id)
	case string(work.PhaseExporting), string(work.PhasePulled):
		return fmt.Errorf("session %s was pulled to a machine; continue it there with \"sproozi resume %s\"", id,
			shortID(id))
	}
	return nil
}
