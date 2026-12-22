package home

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/project"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

const (
	ActionStart    = "start"
	ActionAttach   = "attach"
	ActionMove     = "move"
	ActionStatus   = "status"
	ActionCancel   = "cancel"
	ActionRecover  = "recover"
	ActionPull     = "pull"
	ActionResume   = "resume"
	ActionStop     = "stop"
	ActionSessions = "sessions"
	ActionRemove   = "remove"
	// ActionRemoteOn and ActionRemoteOff switch a running session's remote
	// control (ADR 0098), ActionRemoteWait asks again whether it is on, and
	// ActionRemoteUndo ends a command that failed.
	ActionRemoteOn   = string(session.RemoteSwitchOn)
	ActionRemoteWait = string(session.RemoteWait)
	ActionRemoteOff  = string(session.RemoteSwitchOff)
	ActionRemoteUndo = string(session.RemoteUndo)
	controlLimit     = 32 << 10
	responseLimit    = 2 << 20
)

type Request struct {
	Action         string     `json:"action"`
	ID             string     `json:"id"`
	OperationID    string     `json:"operationId,omitempty"`
	Destination    string     `json:"destination,omitempty"`
	Workspace      string     `json:"workspace,omitempty"`
	IncludeIgnored []string   `json:"includeIgnored,omitempty"`
	Source         string     `json:"source,omitempty"`
	Project        project.ID `json:"project,omitempty"`
	// Harness selects a configured local harness for start; empty selects
	// the primary local placement's harness.
	Harness harness.NativeKind `json:"harness,omitempty"`
	// HarnessArgs are the user's own arguments for the stock harness of a
	// start or resume, appended to the harness command line.
	HarnessArgs []string `json:"harnessArgs,omitempty"`
	// Login names the login a start signs in with, for a harness that signs
	// in itself; empty is harness.DefaultLogin.
	Login string `json:"login,omitempty"`
	// MaxDuration is a start's or resume's choice of deadline: "none" or a
	// positive Go duration. Empty keeps the session's choice, or the home's
	// maxDuration. An older service refuses the field (ADR 0056).
	MaxDuration string `json:"maxDuration,omitempty"`
	// RemoteControl launches a start's or resume's harness for remote
	// control, where that needs a launch of its own (ADR 0098).
	RemoteControl bool `json:"remoteControl,omitempty"`
	// Confirmed is the Verdict that a person confirmed a remove for. Empty means
	// that nobody was asked about one.
	Confirmed string `json:"confirmed,omitempty"`
	// Anyway lets a stop or move begin although the save would leave something out.
	Anyway bool `json:"anyway,omitempty"`
	// Remote selects a remote executor through a kubeconfig context for move
	// or pull. The service reaches it from its own environment and records it.
	Remote *remote.Selection `json:"remote,omitempty"`
}
type Response struct {
	Status   *Status  `json:"status,omitempty"`
	Error    string   `json:"error,omitempty"`
	Sessions []Status `json:"sessions,omitempty"`
	// RemoteControl answers a remote-control action.
	RemoteControl *harness.RemoteStatus `json:"remoteControl,omitempty"`
	// Proxy describes the gateway's outgoing proxy, by scheme, host and
	// port only, on a session listing. The service takes it from the
	// environment of the command that started it, which the asking command's
	// own environment need not match.
	OutgoingProxy string `json:"proxy,omitempty"`
	// PID is the service's own process ID, on a session listing. Only the
	// process that owns the state directory's stores serves this socket, so
	// "sproozi service stop" signals the process that answered.
	PID int `json:"pid,omitempty"`
	// CleanupHeld names, on a session listing, the files that keep the service
	// from deleting what no session needs, and why.
	CleanupHeld string `json:"cleanupHeld,omitempty"`
	// UnknownSession says Error reports that home retains no such session.
	UnknownSession bool `json:"unknownSession,omitempty"`
	// Rejected says Error reports a request home refused before recording
	// anything, so repeating it unchanged cannot help.
	Rejected bool `json:"rejected,omitempty"`
	// SaveFailed says Error reports a stop whose agent stopped and whose save failed:
	// the session is known to be stopping, and stopping again goes on.
	SaveFailed bool `json:"saveFailed,omitempty"`
}

// ErrRejected matches a reply to a request home refused before recording it.
var ErrRejected = errors.New("home: request rejected")

type rejectedError string

func (e rejectedError) Error() string        { return string(e) }
func (e rejectedError) Is(target error) bool { return target == ErrRejected }

// ErrUnknownSession matches a reply that home retains no session with the
// requested UUID, so the client knows a retry cannot help.
var ErrUnknownSession = errors.New("no such session on this machine")

type saveFailedError string

func (e saveFailedError) Error() string        { return string(e) }
func (e saveFailedError) Is(target error) bool { return target == session.ErrSaveFailed }

type unknownSessionError string

func (e unknownSessionError) Error() string        { return string(e) }
func (e unknownSessionError) Is(target error) bool { return target == ErrUnknownSession }

// replyError turns a reply's error text back into an error.
func replyError(r Response) error {
	switch {
	case r.Error == "":
		return nil
	case r.UnknownSession:
		return unknownSessionError(r.Error)
	case r.Rejected:
		return rejectedError(r.Error)
	case r.SaveFailed:
		return saveFailedError(r.Error)
	}
	return errors.New(r.Error)
}

// unknownSession replaces a missing-file error with the actionable reply when
// home retains neither a pulled session nor an execution with this UUID. Start
// creates the UUID and pull imports it, so neither reports it as unknown.
func (s *Service) unknownSession(q Request, err error) (Response, bool) {
	if q.Action == ActionStart || q.Action == ActionPull || !work.CanonicalID(q.ID) ||
		err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Response{}, false
	}
	if _, catalogErr := s.readCatalog(q.ID); !errors.Is(catalogErr, fs.ErrNotExist) {
		return Response{}, false
	}
	if _, inspectErr := s.coordinator.Inspect(q.ID); !errors.Is(inspectErr, fs.ErrNotExist) {
		return Response{}, false
	}
	return Response{UnknownSession: true, Error: fmt.Sprintf(
		"no session %s on this machine; \"sproozi ls\" lists sessions", q.ID)}, true
}

// SocketPath returns the private local control address for a home directory.
func SocketPath(directory string) string { return socketPath(directory) }

// SocketPathProblem states why a control socket path given explicitly, such
// as with --socket, is too long for this platform, or returns "".
func SocketPathProblem(path string) string { return controlPathLength(path) }

// Serve starts the home gateway before the private control socket. Disconnecting
// a client does not cancel its durable start/move intent or the native process.
// A separate validated cancellation request interrupts graceful work through the
// service's operation control before waiting for its journal mutation mutex.
// Daemon shutdown releases ownership; it does not claim allocations stopped.
func (s *Service) Serve(ctx context.Context) error {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, len(s.stacks))
	addresses := make([]string, 0, len(s.stacks))
	for _, stack := range s.stacks {
		server := stack.server
		server.BaseContext = func(net.Listener) context.Context { return run }
		gatewayListener, err := listenGateway(server.Addr)
		if err != nil {
			return err
		}
		if gateway, ok := server.Handler.(*proxytransport.Gateway); ok {
			gatewayListener = gateway.LimitListener(gatewayListener)
		}
		addresses = append(addresses, gatewayListener.Addr().String())
		go func() { done <- server.Serve(tls.NewListener(gatewayListener, server.TLSConfig)) }()
		defer func() { _ = server.Close() }()
	}
	go s.certs.run(run)
	go s.watchExits(run)
	go s.releaseStopped(run)
	path := SocketPath(s.config.Directory)
	listener, err := listenControl(path)
	if errors.Is(err, errControlListening) {
		return fmt.Errorf("home: control socket %s: another process is listening there; stop it first "+
			"(a Sproozi service for directory %s, or another program using that path)", path, s.config.Directory)
	} else if addressInUse(err) {
		return fmt.Errorf("home: control socket %s: address already in use; stop the other Sproozi service for "+
			"directory %s", path, s.config.Directory)
	} else if err != nil {
		return fmt.Errorf("home: control socket %s: %w", path, err)
	}
	defer func() { _ = listener.Close() }()
	if s.log != nil {
		_, _ = fmt.Fprintf(s.log, "Started the Sproozi service: control socket %s, gateway %s\n", path, strings.Join(addresses, ", "))
	}
	var workers sync.WaitGroup
	var connections sync.Map
	shutdown := make(chan struct{})
	defer close(shutdown)
	go func() {
		select {
		case <-run.Done():
		case <-shutdown:
		}
		_ = listener.Close()
		connections.Range(func(key, value any) bool { _ = key.(net.Conn).Close(); return true })
	}()
	go func() {
		select {
		case <-done:
			cancel()
		case <-shutdown:
		}
	}()
	slots := make(chan struct{}, maxControlConnections)
	for {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			cancel()
			workers.Wait()
			if ctx.Err() != nil {
				if s.log != nil {
					_, _ = fmt.Fprintln(s.log, "Stopped the Sproozi service")
				}
				return nil
			}
			return errors.New("home: gateway or control listener stopped")
		}
		select {
		case slots <- struct{}{}:
		default:
			refuseBusy(conn)
			continue
		}
		connections.Store(conn, struct{}{})
		workers.Go(func() { defer func() { connections.Delete(conn); <-slots; _ = conn.Close() }(); s.handle(run, conn) })
	}
}

// addressInUse reports a bind refused because another listener holds the
// address. Windows reports WSAEADDRINUSE (10048) rather than EADDRINUSE.
func listenGateway(address string) (net.Listener, error) {
	listener, err := net.Listen("tcp4", address)
	if addressInUse(err) {
		return nil, fmt.Errorf("home: gateway.listen %q: address already in use; stop the other process or choose "+
			"another port (and local.gatewayPort)", address)
	} else if err != nil {
		return nil, fmt.Errorf("home: gateway.listen %q: %w", address, err)
	}
	return listener, nil
}

// CheckListen reports a gateway.listen address that serve could not bind,
// before Open creates or records anything under the home directory. Serve
// binds again and still reports a port taken in between. A port held by a
// home daemon that answers on this directory's control socket is reported as
// that daemon, so a second serve is not told to change ports.
func CheckListen(ctx context.Context, c Config) error {
	addresses := []string{c.Gateway.Listen}
	if stacks, err := localConfigs(c); err == nil {
		addresses = addresses[:0]
		for _, stack := range stacks {
			addresses = append(addresses, stack.gateway.Listen)
		}
	}
	for _, address := range addresses {
		listener, err := listenGateway(address)
		if err != nil {
			if daemonRunning(ctx, c.Directory) {
				return anotherDaemon(c.Directory)
			}
			return err
		}
		if err = listener.Close(); err != nil {
			return err
		}
	}
	return nil
}

// daemonRunning dials the directory's control socket without creating
// anything; only a live home daemon answers it.
func daemonRunning(ctx context.Context, directory string) bool {
	conn, err := dialControl(ctx, socketPath(directory))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func anotherDaemon(directory string) error {
	return fmt.Errorf("home: another Sproozi service is using directory %s; stop it first", directory)
}

func addressInUse(err error) bool {
	var errno syscall.Errno
	return errors.Is(err, syscall.EADDRINUSE) || errors.As(err, &errno) && errno == 10048
}

func readLine(reader *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		if len(line)+len(part) > max {
			return nil, errors.New("home: control frame exceeds bound")
		}
		line = append(line, part...)
		if err == nil {
			return line, nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
	}
}

// handleAttach answers an attach request, then carries the terminal over conn.
func (s *Service) handleAttach(ctx context.Context, q Request, encoder *json.Encoder, reader io.Reader, conn net.Conn) {
	if unknown, ok := s.unknownSession(q, nil); ok {
		_ = encoder.Encode(unknown)
		return
	}
	if problem := s.attachProblem(ctx, q.ID); problem != nil {
		_ = encoder.Encode(Response{Error: problem.Error(), Rejected: errors.Is(problem, ErrRejected)})
		return
	}
	if err := encoder.Encode(Response{}); err != nil {
		return
	}
	if err := s.Attach(ctx, q.ID, reader, conn); err != nil {
		_ = encoder.Encode(struct {
			Error string `json:"error"`
		}{Error: "home: native attachment unavailable: " + err.Error()})
	}
}

func (s *Service) handle(ctx context.Context, conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	data, err := readLine(reader, controlLimit)
	var q Request
	if err == nil {
		err = decode(data, &q)
	}
	if err == nil {
		err = validateRequest(q)
	}
	_ = conn.SetReadDeadline(time.Time{})
	encoder := json.NewEncoder(conn)
	if err != nil {
		_ = encoder.Encode(Response{Error: "home: invalid control request", Rejected: true})
		return
	}
	if q.Action == ActionAttach {
		s.handleAttach(ctx, q, encoder, reader, conn)
		return
	}
	// Named before the command runs, which may retire the execution it names.
	subject := q.ID
	if q.Action != ActionSessions {
		subject = s.sessionOf(q.ID)
	}
	var status Status
	var sessions []Status
	var remoteControl *harness.RemoteStatus
	switch q.Action {
	case ActionStart:
		status, err = s.StartWithMaxDuration(ctx, q.ID, q.OperationID, q.Workspace, q.Harness, q.IncludeIgnored, q.HarnessArgs, q.Login, q.MaxDuration,
			q.RemoteControl)
	case ActionMove:
		destination := q.Destination
		if q.Remote != nil {
			destination, err = s.reachExecutor(ctx, *q.Remote)
		}
		if err == nil {
			move := s.MoveWhole
			if q.Anyway {
				move = s.Move
			}
			status, err = move(ctx, q.ID, q.OperationID, destination)
		}
	case ActionStatus:
		status, err = s.Status(q.ID)
	case ActionCancel:
		status, err = s.Cancel(ctx, q.ID, q.OperationID)
	case ActionRecover:
		status, err = s.Recover(ctx, q.ID)
	case ActionPull:
		// A pull already begun continues with its own executor; the selection
		// only records that executor again once this service forgot it.
		source := q.Source
		switch {
		case q.Remote != nil && !s.pullRetained(q.ID):
			source, err = s.reachExecutor(ctx, *q.Remote)
		case q.Remote != nil:
			err = s.reachPullSource(ctx, q.ID, *q.Remote)
		}
		if err == nil {
			status, err = s.Pull(ctx, q.ID, q.OperationID, source)
		}
	case ActionResume:
		status, err = s.ResumeWithMaxDuration(ctx, q.ID, q.OperationID, q.HarnessArgs, q.MaxDuration, q.RemoteControl)
	case ActionStop:
		stop := s.StopWhole
		if q.Anyway {
			stop = s.Stop
		}
		status, err = stop(ctx, q.ID, q.OperationID)
	case ActionSessions:
		sessions, err = s.Sessions(work.SessionQuery{Project: q.Project})
	case ActionRemove:
		status, err = s.RemoveConfirmed(ctx, q.ID, q.Confirmed)
	case ActionRemoteOn, ActionRemoteWait, ActionRemoteOff, ActionRemoteUndo:
		var state harness.RemoteStatus
		if state, err = s.Remote(ctx, q.ID, session.RemoteOrder(q.Action), q.OperationID); err == nil {
			remoteControl = &state
		}
	}
	response := Response{Sessions: sessions, RemoteControl: remoteControl}
	if q.Action == ActionSessions {
		response.OutgoingProxy, response.PID, response.CleanupHeld = s.proxy, os.Getpid(), s.held()
	}
	if status.ID != "" {
		response.Status = &status
	}
	if err != nil {
		err = needsRecovery(s.damageError(ctx, q, err), subject, s.continueCommand(q))
		response.Error = err.Error()
		response.Rejected = errors.Is(err, ErrRejected)
		response.SaveFailed = errors.Is(err, session.ErrSaveFailed)
		if unknown, ok := s.unknownSession(q, err); ok {
			response = unknown
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = encoder.Encode(response)
}

// needsRecovery names the commands that unblock a session whose earlier
// operation is unfinished or cancelled. Repeating the refused request cannot
// help, so the reply is a rejection without a retry hint.
func needsRecovery(err error, id, continueWith string) error {
	if _, ok := errors.AsType[*session.CannotStop](err); ok {
		// Its outcome is known: nothing changed, or the stop stays pending. Only putting
		// its cause right helps.
		return rejectedError(fmt.Sprintf("session %s: %v", id, err))
	}
	if _, ok := errors.AsType[*session.LeavesOut](err); ok {
		again := fmt.Sprintf("stop again, or save it without this: \"sproozi stop %s --anyway\"", id)
		if continueWith != ActionStop {
			again = "move it again, or move it without this: repeat the command with --anyway"
		}
		return rejectedError(fmt.Sprintf("%v\nThe session runs on as it was. Put this right in it (\"sproozi attach %s\") and %s", err, id, again))
	}
	switch {
	case errors.Is(err, harness.ErrOlderImageChat):
		return rejectedError(fmt.Sprintf("%v. The session runs on as it was. Copy its files out as the upgrade guide "+
			"says (https://github.com/andrewmccall/sproozi/blob/main/docs/guides/install.md#upgrade), then end it with \"sproozi cancel %s\", which discards everything "+
			"you didn't copy", err, id))
	case errors.Is(err, harness.ErrNativeDialogOpen):
		return rejectedError(fmt.Sprintf("%v. The session runs on as it was: attach with \"sproozi attach %s\", "+
			"close the dialog, answer the question or finish the turn, and try again. If you can't, \"sproozi cancel %s\" ends the "+
			"session and discards its work", err, id, id))
	case errors.Is(err, harness.ErrNativeTurnPending):
		return rejectedError(fmt.Sprintf("%v; the session keeps running with its terminal input paused: run "+
			"\"sproozi %s %s\" to keep waiting, or \"sproozi cancel %s\" to force-stop and discard it",
			err, continueWith, id, id))
	case errors.Is(err, session.ErrStopPending):
		return rejectedError(fmt.Sprintf("session %s is still stopping; run \"sproozi stop %s\" to keep waiting, "+
			"or \"sproozi cancel %s\" to force-stop and discard it", id, id, id))
	case errors.Is(err, session.ErrRecoveryRequired):
		return rejectedError(fmt.Sprintf("%v; run \"sproozi recover %s\" to finish it, or \"sproozi cancel %s\" "+
			"to stop and discard it now", err, id, id))
	case errors.Is(err, session.ErrCancellationUnfinished):
		return rejectedError(fmt.Sprintf("%v; run \"sproozi recover %s\" to finish the cancellation", err, id))
	case errors.Is(err, session.ErrSessionCancelled):
		return cancelledProblem(id)
	case errors.Is(err, session.ErrEndUnproven):
		return unprovenProblem(id, err)
	case errors.Is(err, session.ErrStartRefused):
		return refusedProblem(id, err)
	case errors.Is(err, session.ErrDeadlinePassed):
		return deadlineProblem(id)
	case errors.Is(err, session.ErrJournalFull):
		// Nothing was recorded and a retry meets the same refusal; the
		// reply names the way on.
		return rejectedError(err.Error())
	}
	return err
}

// unprovenProblem says a start or move reached its deadline, or was refused
// by its destination, but could not be ended yet, because the placement has
// not shown that nothing runs at the destination, and how each way on works
// (ADRs 0060 and 0067).
func unprovenProblem(id string, err error) error {
	why, unproven := fmt.Sprintf("session %s reached its deadline before it started", id), err.Error()
	if refused, ok := errors.AsType[*session.StartRefused](err); ok {
		// The refusal leads the reply; what is unproven follows once.
		why = fmt.Sprintf("session %s can never start at its destination: %s", id, refusalReason(err))
		unproven = strings.TrimSuffix(unproven, ": "+refused.Error())
	}
	return rejectedError(fmt.Sprintf("%s, but %s; repeat the command "+
		"once Docker or the cluster is reachable to end the start with the work kept, or run \"sproozi cancel %s\", "+
		"which records the cancellation now and finishes it once the placement can show that nothing runs there",
		why, strings.TrimPrefix(unproven, "session: "), id))
}

// refusalReason is the reason of the placement's refusal err carries, or
// what it says without one; "" when err carries none.
func refusalReason(err error) string {
	var refused *session.StartRefused
	if !errors.As(err, &refused) {
		return ""
	}
	if refused.Reason == "" {
		return strings.TrimPrefix(session.ErrStartRefused.Error(), "session: ")
	}
	return refused.Reason
}

// refusedProblem says the destination refused a start or move for good, so
// the session stopped with its work kept, and names the one command that
// continues it (ADR 0067).
func refusedProblem(id string, err error) error {
	if refused, ok := errors.AsType[*session.StartRefused](err); ok && refused.Here {
		return rejectedError(fmt.Sprintf("session %s can't start on this machine: %s. Its work is kept; once that is "+
			"done, continue it with \"sproozi resume %s\"", id, refusalReason(err), id))
	}
	return rejectedError(fmt.Sprintf("session %s can never start at its destination: %s, so it is stopped with its "+
		"work kept; continue it on this machine with \"sproozi resume %s\"", id, refusalReason(err), id))
}

// deadlineProblem says a start or move reached its deadline first, so the
// session stopped with its work kept, and names the one command that
// continues it (ADR 0060).
func deadlineProblem(id string) error {
	return rejectedError(fmt.Sprintf("session %s reached its deadline before it started, so it is stopped with its "+
		"work kept; continue it on this machine with \"sproozi resume %s\", which gives it a new deadline", id, id))
}

// cancelledProblem says a cancelled session cannot continue and how to remove it.
func cancelledProblem(id string) error {
	return problem(id, state{phase: Phase(session.PhaseCancelled)})
}

// sessionOf is the session a refusal names for id: the session itself, or,
// for the current execution of a catalogued session, that session, so a
// command names the same session whichever ID it was given. An execution its
// session no longer records, or that has none, is named as given.
func (s *Service) sessionOf(id string) string {
	if _, err := s.readCatalog(id); !os.IsNotExist(err) {
		return id
	}
	execution, err := s.coordinator.Inspect(id)
	if err != nil || execution.Session == "" {
		return id
	}
	if owner, err := s.readCatalog(execution.Session); err == nil && owner.Current == id {
		return execution.Session
	}
	return id
}

// continueCommand names the command that keeps waiting for a request's
// pending operation: stop for a stop, recover for anything else.
func (s *Service) continueCommand(q Request) string {
	switch q.Action {
	case ActionStop:
		return ActionStop
	case ActionMove:
		return ActionRecover
	}
	execution, _, err := s.resolveSession(q.ID, q.Action)
	if err != nil {
		return ActionRecover
	}
	r, err := s.coordinator.Inspect(execution)
	if err == nil && r.PendingOperation != "" && r.Operations[len(r.Operations)-1].Finalize {
		return ActionStop
	}
	return ActionRecover
}

func validateRequest(q Request) error {
	if err := validateCommonRequest(q); err != nil {
		return err
	}
	if q.Action == ActionSessions {
		if q.ID != "" || q.OperationID != "" || q.Workspace != "" || q.Destination != "" {
			return errors.New("home: unexpected session listing fields")
		}
		return nil
	}
	if !work.CanonicalID(q.ID) {
		return errors.New("home: invalid session UUID")
	}
	switch q.Action {
	case ActionStart:
		if !work.CanonicalID(q.OperationID) || !filepath.IsAbs(q.Workspace) || q.Destination != "" {
			return errors.New("home: invalid start")
		}
	case ActionMove:
		if !work.CanonicalID(q.OperationID) || (q.Destination == "") == (q.Remote == nil) || q.Workspace != "" {
			return errors.New("home: invalid move")
		}
	case ActionPull:
		if !validPull(q) {
			return errors.New("home: invalid pull")
		}
	case ActionResume, ActionStop, ActionCancel:
		if !work.CanonicalID(q.OperationID) || q.Workspace != "" || q.Destination != "" {
			return errors.New("home: invalid execution intent")
		}
	case ActionRemoteOn, ActionRemoteWait, ActionRemoteOff, ActionRemoteUndo:
		return validateRemote(q)
	case ActionAttach, ActionStatus, ActionRecover, ActionRemove:
		if q.OperationID != "" || q.Workspace != "" || q.Destination != "" {
			return errors.New("home: unexpected control fields")
		}
	default:
		return errors.New("home: unsupported control action")
	}
	return nil
}

// validateRemote checks a remote-control request. Its operation is the person's
// command, the same in each of its requests.
func validateRemote(q Request) error {
	if q.OperationID != "" && !work.CanonicalID(q.OperationID) || q.Workspace != "" || q.Destination != "" {
		return errors.New("home: unexpected control fields")
	}
	return nil
}

// validPull reports a pull request's fields as usable. Without an operation
// the service uses its installation's own.
func validPull(q Request) bool {
	return (q.OperationID == "" || work.CanonicalID(q.OperationID)) && (q.Source == "" || q.Remote == nil) &&
		q.Workspace == "" && q.Destination == ""
}

// errControlListening reports a control socket or pipe that a live process
// already serves; Serve never replaces it.
var errControlListening = errors.New("home: control socket has a live listener")

// ErrControlUnavailable reports that no home daemon is listening on the
// control address. It names the executor (docker) and its owner (home) as
// command output and --executor do.
var ErrControlUnavailable = errors.New("no Sproozi service is listening on the control socket")

func connect(ctx context.Context, path string, q Request) (net.Conn, *bufio.Reader, error) {
	if err := validateRequest(q); err != nil {
		return nil, nil, err
	}
	conn, err := dialControl(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	if err = json.NewEncoder(conn).Encode(q); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, bufio.NewReader(conn), nil
}

func Call(ctx context.Context, path string, q Request) (Response, error) {
	var response Response
	conn, reader, err := connect(ctx, path, q)
	if err != nil {
		return response, err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	data, err := readLine(reader, responseLimit)
	if err != nil {
		return response, err
	}
	if err = decode(data, &response); err != nil {
		return response, err
	}
	return response, replyError(response)
}

var _ io.Closer = (*Service)(nil)

func validateCommonRequest(q Request) error {
	if q.Project != "" && (q.Action != ActionSessions || !project.ValidID(q.Project)) {
		return errors.New("home: project filters require sessions and a valid project ID")
	}

	if err := workspace.ValidateIgnoredPaths(q.IncludeIgnored); err != nil {
		return err
	}
	if q.Action != ActionStart && len(q.IncludeIgnored) != 0 {
		return errors.New("home: ignored file selection is start intent")
	}
	if q.Harness != "" && (q.Action != ActionStart || q.Harness.Validate() != nil) {
		return errors.New("home: harness selection applies only to start")
	}
	if q.Action != ActionPull && q.Source != "" {
		return errors.New("home: source is pull intent")
	}
	if q.Remote != nil {
		if q.Action != ActionPull && q.Action != ActionMove {
			return errors.New("home: a kubeconfig context selects a move destination or pull source only")
		}
		if err := q.Remote.Validate(); err != nil {
			return err
		}
	}
	if len(q.HarnessArgs) != 0 && q.Action != ActionStart && q.Action != ActionResume {
		return errors.New("home: only start and resume take harness arguments")
	}
	if q.Login != "" && q.Action != ActionStart {
		return errors.New("home: only start takes a login; a session keeps the one it started with")
	}
	if q.RemoteControl && q.Action != ActionStart && q.Action != ActionResume {
		return errors.New("home: only start and resume launch for remote control")
	}
	if q.MaxDuration != "" {
		if q.Action != ActionStart && q.Action != ActionResume {
			return errors.New("home: only start and resume take a maximum duration")
		}
		if _, err := deadline.ParseMaxDuration(q.MaxDuration); err != nil {
			return errors.New("home: maxDuration: " + err.Error())
		}
	}
	return nil
}

// maxControlConnections bounds concurrent control requests.
const maxControlConnections = 16

// errServiceBusy is the reply to a control connection over the limit, so the
// CLI reports why instead of a bare connection reset.
var errServiceBusy = fmt.Sprintf("home: the Sproozi service is already handling %d requests; retry shortly", maxControlConnections)

// refuseBusy answers one line and closes, without reading the request or
// waiting on a slow client.
func refuseBusy(conn net.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = json.NewEncoder(conn).Encode(Response{Error: errServiceBusy})
	_ = conn.Close()
}
