package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/localsetup"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/google/uuid"
	"golang.org/x/term"
)

// homeActions maps the commands this machine's service runs to its requests.
var homeActions = map[string]string{
	cmdRun: home.ActionStart, cmdStatus: home.ActionStatus, cmdAttach: home.ActionAttach, cmdStop: home.ActionStop,
	cmdResume: home.ActionResume, cmdCancel: home.ActionCancel, cmdRemove: home.ActionRemove, cmdMove: home.ActionMove,
	cmdPull: home.ActionPull, cmdRecover: home.ActionRecover,
}

// mutations change state and carry an operation ID, so a request whose
// outcome is unknown can be repeated exactly. A pull without --operation
// carries none: the service uses its installation's own for the session, so
// a plain repeat continues the same pull.
var mutations = []string{cmdRun, cmdStop, cmdResume, cmdCancel, cmdMove, cmdPull}

// session runs a session command: on a cluster when --context or --namespace
// names one (pull always imports to this machine), otherwise on this machine.
func (q *options) session(ctx context.Context) error {
	if q.cluster && q.action() != cmdPull && q.action() != cmdMove {
		return q.remoteSession(ctx)
	}
	if err := q.load(); err != nil {
		return err
	}
	if q.action() == cmdAttach && !term.IsTerminal(int(os.Stdin.Fd())) {
		return errNoTerminal
	}
	if q.action() == cmdRun {
		if err := q.prepareRun(); err != nil {
			return err
		}
	}
	if q.action() == cmdRun || q.action() == cmdResume {
		q.releaseImageNotice()
	}
	if slices.Contains(mutations, q.action()) && q.action() != cmdPull && q.operation == "" {
		q.operation = uuid.NewString()
	}
	if err := q.ensureService(ctx); err != nil {
		return err
	}
	if err := q.resolveID(ctx); err != nil {
		return err
	}
	if err := q.confirmLocalRemoval(ctx); err != nil {
		return err
	}
	request, done, err := q.request(ctx)
	if done || err != nil {
		return err
	}
	stopNotice := waitNotice(ctx, q)
	response, err := home.Call(ctx, q.socket, request)
	stopNotice()
	if err != nil {
		return q.callError(ctx, err)
	}
	if response.Status == nil {
		return errors.New("the service sent no session status")
	}
	attachNow := (q.action() == cmdRun || q.action() == cmdResume) && !q.detach && !q.remote
	noTerminal := attachNow && !term.IsTerminal(int(os.Stdin.Fd()))
	if noTerminal {
		// The session runs either way; only attaching needs a terminal.
		attachNow, q.detach = false, true
	}
	if err = q.printStatus(*response.Status); err != nil {
		return err
	}
	if noTerminal {
		_, _ = fmt.Fprintf(plainStderr(), "Standard input is not a terminal, so this command did not attach; "+
			"run \"sproozi attach %s\" from a terminal\n", shortID(q.id))
	}
	if q.remote {
		return q.controlRemotely(ctx, q.localControlled(*response.Status))
	}
	if attachNow {
		return q.homeError(attach(ctx, q.socket, q.id, q.allowClipboard))
	}
	return nil
}

// callError explains a failed request. Only one whose outcome is unknown,
// including one interrupted before the reply, is worth repeating, with the
// same session and operation.
func (q *options) callError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		err = errors.New("interrupted before the service replied")
	}
	if q.action() == cmdPull && q.operation == "" && refusesRequest(err) {
		// A service up to v0.3.1 requires the operation, so nothing was pulled.
		return fmt.Errorf("the running Sproozi service is older than this command, so nothing was pulled; run "+
			"\"sproozi service stop\" and %q to update it, then pull again", startServiceCommand)
	}
	if q.remote && refusesRequest(err) {
		return fmt.Errorf("%w; nothing was started", errServiceWithoutRemote)
	}
	repeatable := q.operation != "" || q.action() == cmdPull
	// A failed save has a known outcome: the session is stopping, and stopping again
	// goes on.
	if repeatable && !errors.Is(err, home.ErrUnknownSession) && !errors.Is(err, home.ErrRejected) &&
		!errors.Is(err, home.ErrControlUnavailable) && !errors.Is(err, session.ErrSaveFailed) {
		return &retryError{err: q.homeError(err), id: q.id, operation: q.operation, newSession: q.action() == cmdRun}
	}
	return q.homeError(err)
}

// request builds the service request. done reports a command that finished
// without one: attach, or cancelling a session already cancelled.
func (q *options) request(ctx context.Context) (home.Request, bool, error) {
	request := home.Request{Action: homeActions[q.action()], ID: q.id, OperationID: q.operation,
		IncludeIgnored: q.includeIgnored, Harness: harness.NativeKind(q.harness), HarnessArgs: q.harnessArgs, Login: q.login,
		MaxDuration: q.maxDuration, RemoteControl: q.remote, Confirmed: q.confirmed, Anyway: q.anyway}
	switch q.action() {
	case cmdRun:
		request.Workspace = q.path
	case cmdResume:
		if !q.remote {
			break
		}
		// A service that can't say leaves the refusal to the resume itself.
		if status, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionStatus, ID: q.id}); err == nil &&
			status.Status != nil {
			return request, false, q.refuseRemote(status.Status.Harness)
		}
	case cmdAttach:
		return request, true, q.homeError(attach(ctx, q.socket, q.id, q.allowClipboard))
	case cmdRemote:
		ctx, cancel := q.remoteContext(ctx)
		defer cancel()
		status, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionStatus, ID: q.id})
		if err != nil || status.Status == nil {
			return request, true, q.homeError(errors.Join(err))
		}
		return request, true, q.controlRemotely(ctx, q.localControlled(*status.Status))
	case cmdMove:
		if q.local {
			request.Destination = home.LocalAlias
			break
		}
		selection, err := selectRemote(q.context, q.namespace)
		if err != nil {
			return request, true, err
		}
		request.Remote = &selection
	case cmdPull:
		// A pull the service already began continues from its own source, so
		// a retry needs no context. Otherwise the selection names the cluster.
		selection, err := selectRemote(q.context, q.namespace)
		if err != nil && q.cluster {
			return request, true, err
		}
		if err == nil {
			request.Remote = &selection
		}
	case cmdCancel:
		// Cancelling a cancelled session succeeds without another request.
		if status, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionStatus, ID: q.id}); err == nil &&
			status.Status != nil && status.Status.Phase == phaseCancelled {
			return request, true, q.printStatus(*status.Status)
		}
	}
	return request, false, nil
}

// prepareRun fills a local run's workspace, session ID and agent.
func (q *options) prepareRun() error {
	if q.path == "" {
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		q.path = dir
	}
	if q.id == "" {
		q.id = uuid.NewString()
	} else if !work.CanonicalID(q.id) {
		return usagef("--id must be a full session UUID")
	}
	if q.harness != "" || q.fixed.Directory != "" {
		if err := q.refuseRemote(cmp.Or(harness.NativeKind(q.harness), q.fixed.Local.Harness)); err != nil {
			return err
		}
	}
	if q.harness == "" || q.fixed.Directory == "" {
		return nil
	}
	configured := []string{string(q.fixed.Local.Harness)}
	for _, h := range q.fixed.Harnesses {
		configured = append(configured, string(h.Harness))
	}
	if !slices.Contains(configured, q.harness) {
		return fmt.Errorf("%s is not set up on this machine; add it with \"sproozi init --harness %s\"", q.harness, q.harness)
	}
	return nil
}

// homeError names the service's state in plain words.
func (q *options) homeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, home.ErrControlUnavailable):
		command := startServiceCommand
		if q.configPath != "" {
			command = startCommand(q.configPath)
		}
		return &serviceDown{err: err, command: command}
	case errors.Is(err, home.ErrUnknownSession):
		return fmt.Errorf("no session %s on this machine; %s", q.id, clusterSessionHint)
	case q.maxDuration != "" && strings.Contains(err.Error(), `unknown field "maxDuration"`):
		// An older service refuses the field, so nothing was started.
		return fmt.Errorf("the running Sproozi service is older than this command and does not accept "+
			"--max-duration; nothing was started. Run \"sproozi service stop\" and %q to update it, "+
			"or leave out --max-duration", startServiceCommand)
	}
	return err
}

// clusterSessionHint follows a session command's "not on this machine": the
// command looks no further, even for a session "sproozi ls" lists.
const clusterSessionHint = "\"sproozi ls\" lists sessions, and a session in a cluster needs --cluster or --context"

// resolveLocalID completes a session ID prefix from this machine's sessions.
func (q *options) resolveLocalID(ctx context.Context) error {
	if work.CanonicalID(q.id) {
		return nil
	}
	response, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionSessions})
	if err != nil {
		return q.homeError(err)
	}
	ids := make([]string, 0, len(response.Sessions))
	for _, s := range response.Sessions {
		if strings.HasPrefix(s.ID, q.id) {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("no session ID starts with %s on this machine; %s", q.id, clusterSessionHint)
	}
	q.id, err = q.matchID(ids)
	return err
}

// resolveID completes a session ID prefix: from the cluster as well for pull,
// from this machine otherwise. run creates its ID, and remote may go without one.
func (q *options) resolveID(ctx context.Context) error {
	switch q.action() {
	case cmdRun:
		return nil
	case cmdPull:
		return q.resolvePullID(ctx)
	case cmdRemote:
		if err := q.chooseLocal(ctx); err != nil {
			return err
		}
	}
	return q.resolveLocalID(ctx)
}

// resolvePullID completes a session ID prefix for pull from the cluster's
// sessions as well as this machine's, since the session usually lives only in
// the cluster until the pull.
func (q *options) resolvePullID(ctx context.Context) error {
	if work.CanonicalID(q.id) {
		return nil
	}
	var ids []string
	if response, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionSessions}); err == nil {
		for _, s := range response.Sessions {
			ids = append(ids, s.ID)
		}
	}
	target, err := resolveRemote(ctx, q.context, q.namespace)
	if err != nil {
		return fmt.Errorf("%w; or give the full session ID", err)
	}
	defer func() { _ = target.Client.Close() }()
	views, err := target.Client.List(ctx, work.SessionQuery{})
	if err != nil {
		return fmt.Errorf("cluster %s did not list its sessions to complete %s: %s; give the full session ID",
			target.Name, q.id, executorCause(err))
	}
	for _, v := range views {
		ids = append(ids, v.ID)
	}
	q.id, err = q.matchID(ids)
	return err
}

// matchID finds the one ID that starts with the ID this command was given.
func (q *options) matchID(ids []string) (string, error) {
	var matches []string
	for _, id := range ids {
		if strings.HasPrefix(id, q.id) && !slices.Contains(matches, id) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no session ID starts with %s; \"%s\" lists sessions", q.id, q.listCommand())
	}
	return "", fmt.Errorf("%s matches %d sessions (%s); give more of the ID", q.id, len(matches),
		strings.Join(matches, ", "))
}

// listCommand lists the sessions this command looks among. A cluster's are
// listed with the command's own flags, which also work on a machine with no
// installation, where a plain "sproozi ls" fails.
func (q *options) listCommand() string {
	if q.cluster && q.action() != cmdMove {
		return "sproozi ls " + q.remoteFlags()
	}
	return "sproozi ls"
}

// ensureService starts an installation's service when a session command
// finds it stopped. A hand-written configuration is left to its administrator.
func (q *options) ensureService(ctx context.Context) error {
	if q.configPath == "" || q.fixed.Directory == "" {
		return nil
	}
	l := localsetup.Layout{Root: filepath.Dir(q.configPath)}
	if _, err := os.Stat(l.Installation()); err != nil || l.Config() != q.configPath {
		return nil
	}
	if status := localsetup.ServiceState(ctx, l, q.fixed); status.Running {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(plainStderr(), "Starting the Sproozi service")
	_, err = localsetup.StartService(ctx, l, q.fixed, executable, 2*time.Minute)
	return err
}

// stopNoticeAfter is how long stop or move waits before saying why it waits.
var stopNoticeAfter = 30 * time.Second

// stopNoticeText says that a stop waits, and how to end the session now
// instead. What exactly it waits for comes with the reply, once the wait is
// over.
func stopNoticeText(id, cancel string) string {
	return fmt.Sprintf("Waiting for the agent in session %s to finish its current turn or command; run \"%s\" in "+
		"another terminal to stop it now instead, which discards the session.\n", id, cancel)
}

// stopPoll is how often a waiting stop or move looks at what it waits for.
var stopPoll = 2 * time.Second

// waitNotice says, once stop or move has waited a while, what it waits for: while
// the save tries again, the same progress as status, and otherwise
// stopNoticeText. The returned function ends it; nothing is printed after that.
func waitNotice(ctx context.Context, q *options) func() {
	if q.action() != cmdStop && q.action() != cmdMove {
		return func() {}
	}
	look := func() string {
		response, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionStatus, ID: q.id})
		if err != nil || response.Status == nil {
			return ""
		}
		return response.Status.Waiting
	}
	return noticeWhile(plainStderr(), shortID(q.id), look)
}

// noticeWhile prints to out what the stop of session id waits for, as look reports
// it, from stopNoticeAfter on, until the returned function is called.
func noticeWhile(out io.Writer, id string, look func() string) func() {
	var mu sync.Mutex
	ended, done := false, make(chan struct{})
	say := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		if !ended {
			_, _ = io.WriteString(out, text)
		}
	}
	first, every := stopNoticeAfter, stopPoll
	go func() {
		said, turn := "", false
		for wait := first; ; wait = every {
			select {
			case <-done:
				return
			case <-time.After(wait):
			}
			switch waiting := look(); {
			case strings.HasPrefix(waiting, checkpoint.Saving):
				// A save that makes progress is never a reason to cancel.
				if waiting != said {
					said = waiting
					say(fmt.Sprintf("Session %s is still stopping: %s\n", id, printable(waiting)))
				}
			case !turn:
				turn = true
				say(stopNoticeText(id, "sproozi cancel "+id))
			}
		}
	}()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if !ended {
			ended = true
			close(done)
		}
	}
}

// remoteSession runs a session command on a cluster's session: status,
// cancel, recover and rm for any session, and attach, stop and resume for an
// interactive one.
func (q *options) remoteSession(ctx context.Context) error {
	switch q.action() {
	case cmdStatus, cmdCancel, cmdRecover, cmdStop, cmdResume, cmdRemove, cmdRemote:
	case cmdAttach:
		// Attaching needs a terminal; find out before reaching the cluster.
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errNoTerminal
		}
	default:
		return usagef("%s works on this machine's sessions; it does not take --context or --namespace", q.action())
	}
	if err := q.loadOptional(); err != nil {
		return err
	}
	target, err := resolveRemote(ctx, q.context, q.namespace)
	if err != nil {
		return err
	}
	client := target.Client
	defer func() { _ = client.Close() }()
	if !work.CanonicalID(q.id) {
		views, err := client.List(ctx, work.SessionQuery{})
		if err != nil {
			return err
		}
		if q.id == "" {
			if err = q.chooseRunning(ctx, "in cluster "+target.Name, runningIn(views)); err != nil {
				return err
			}
		}
		ids := make([]string, 0, len(views))
		for _, v := range views {
			ids = append(ids, v.ID)
		}
		if q.id, err = q.matchID(ids); err != nil {
			return err
		}
	}
	var view work.View
	switch q.action() {
	case cmdStatus:
		view, err = client.Info(ctx, q.id)
	case cmdRecover:
		view, err = client.Recover(ctx, q.id)
	case cmdCancel:
		if view, err = client.Info(ctx, q.id); err == nil && string(view.Phase) == phaseCancelled {
			break
		}
		if q.operation == "" {
			q.operation = uuid.NewString()
		}
		if view, err = client.Cancel(ctx, q.id, q.operation); err != nil {
			// A cancel the cluster refused has a known outcome; only an
			// unavailable executor or a lost connection leaves it unknown.
			var remote *profile.RemoteError
			if errors.As(err, &remote) && remote.Code != profile.CodeUnavailable {
				return err
			}
			return &retryError{err: err, id: q.id, operation: q.operation, remote: q.remoteFlags()}
		}
	case cmdAttach:
		return q.attachRemote(ctx, target, q.id)
	case cmdRemote:
		ctx, cancel := q.remoteContext(ctx)
		defer cancel()
		if view, err = client.Info(ctx, q.id); err == nil {
			if err = q.waitActive(ctx, target, q.id); err == nil {
				err = q.controlRemotely(ctx, q.clusterControlled(target, view))
			}
		}
		return err
	case cmdStop:
		return q.stopRemote(ctx, target)
	case cmdResume:
		return q.resumeRemote(ctx, target)
	case cmdRemove:
		return q.removeRemote(ctx, target)
	}
	if err != nil {
		return err
	}
	return q.printView(target.Name, view)
}

// loadOptional reads the configuration when there is one; remote commands
// do not need an installation on this machine.
func (q *options) loadOptional() error {
	err := q.load()
	path, _ := q.config()
	if _, statErr := os.Stat(path); err != nil && os.IsNotExist(statErr) && q.configPath == "" {
		return nil
	}
	return err
}

// submitRemote starts a task, or without one an interactive session, in a
// cluster. An interactive session uploads PATH when given, and attaches unless
// --detach.
func (q *options) submitRemote(ctx context.Context) error {
	if err := q.loadOptional(); err != nil {
		return err
	}
	target, err := resolveRemote(ctx, q.context, q.namespace)
	if err != nil {
		return err
	}
	client := target.Client
	defer func() { _ = client.Close() }()
	if target.Admits != nil {
		return target.Admits
	}
	if q.operation == "" {
		q.operation = uuid.NewString()
	}
	kind := harness.NativeKind(q.harness)
	if kind == "" {
		kind = q.fixed.Local.Harness
	}
	if kind == "" {
		kind = harness.Default()
	}
	if err = q.refuseRemote(kind); err != nil {
		return err
	}
	submission := work.Submit{RequestID: q.operation, Repository: q.repository, Harness: kind,
		Executor: target.Name, Task: q.task, Project: q.project, WorkspaceFrom: q.workspaceFrom,
		MaxDuration: q.maxDuration, RemoteControl: q.remote}
	interactive := q.task == ""
	if interactive {
		submission.Mode = work.ModeInteractive
		if q.path != "" {
			submission.Workspace, err = captureUpload(ctx, q.path, q.includeIgnored, target.MaxCheckpointBytes)
			if err != nil {
				return err
			}
		}
	}
	// The run receives the profile as it is now; a profile over the
	// cluster's limit refuses the run before anything is submitted.
	if submission.Profile, _, err = agentprofile.ArchiveDirectory(q.fixed.Local.ProfileDirectory); err != nil {
		return fmt.Errorf("profile: %w", err)
	}
	v, err := client.Submit(ctx, submission)
	if err != nil {
		return q.submitError(err, target, kind, interactive)
	}
	if !interactive {
		return q.printView(target.Name, v)
	}
	q.id = v.ID
	return q.startedRemote(ctx, target, v, "Started")
}

// submitError explains a refused submission; only one whose outcome is
// unknown names the operation that repeats it.
func (q *options) submitError(err error, target remoteTarget, kind harness.NativeKind, interactive bool) error {
	cluster := target.Name
	if remote, ok := errors.AsType[*profile.RemoteError](err); ok {
		switch {
		case profile.OwnerFull(remote.Code):
			// Refused, and the message names the remedy: nothing to repeat.
			return err
		case q.maxDuration != "" && remote.Code == profile.CodeDenied:
			return fmt.Errorf("%w: the cluster's maxDuration may not allow --max-duration %s; try a shorter "+
				"duration, or leave it out for the cluster's limit", err, q.maxDuration)
		case interactive && remote.Code == profile.CodeInvalid:
			// An executor older than interactive sessions refuses the mode.
			return fmt.Errorf("%w: the cluster executor %s refused an interactive session; an executor "+
				"older than this release does not know them, so update the executor "+
				"(docs/reference/cluster-executors.md), or give --task to submit a task", err, cluster)
		case remote.Code == profile.CodeUnsupported:
			return harnessRefused(err, target, kind, interactive)
		case q.maxDuration != "" && remote.Code == profile.CodeInvalid:
			// An executor older than --max-duration refuses the field.
			return fmt.Errorf("%w: the cluster executor may be too old for --max-duration; leave it out "+
				"or update the executor", err)
		}
	}
	return fmt.Errorf("%w; the outcome is unknown: to try again, repeat the command with --operation %s",
		err, q.operation)
}

// harnessRefused explains a submission an executor does not run: each
// executor runs one harness, and an executor older than this release may run
// no interactive sessions, or, for Claude Code, no tasks.
func harnessRefused(err error, target remoteTarget, kind harness.NativeKind, interactive bool) error {
	switch {
	case target.Harness != "" && target.Harness != kind:
		return fmt.Errorf("%w: the cluster executor %s runs %s, not %s; give --harness %s, or choose "+
			"the executor for %s with --namespace (docs/reference/cluster-executors.md)",
			err, target.Name, target.Harness, kind, target.Harness, kind)
	case interactive:
		return fmt.Errorf("%w: the cluster executor %s does not run interactive sessions for %s; "+
			"update the executor, or give --task to submit a task", err, target.Name, kind)
	default:
		return fmt.Errorf("%w: the cluster executor %s refused a %s task; an executor older than this "+
			"release may run no %s tasks, so update the executor (docs/reference/cluster-executors.md), or "+
			"leave out --task to start an interactive session", err, target.Name, kind, kind)
	}
}
