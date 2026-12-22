// Package profile transports one fixed trusted placement over authenticated TLS.
// It never exposes Kubernetes credentials, resource templates or an exec API.
package profile

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/strictjson"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

const protocolVersion = 1
const jsonMedia = "application/json"
const headerContentType = "Content-Type"
const headerAuthorization = "Authorization"
const bearerPrefix = "Bearer "
const metadataLimit = int64(96 << 10)
const maxArtifactLimit = int64(256 << 20)
const (
	actionPrepare  = "prepare"
	actionActivate = "activate"
	actionStop     = "stop"
	actionInspect  = "inspect"
	actionAbort    = "abort"
	actionAttach   = "attach"
	actionDescribe = "describe"
	// actionAbortPreparation fences a launch whose preparation never
	// reported an incarnation. An executor older than this action answers
	// 404 invalid_request, as for any unknown action.
	actionAbortPreparation = "abort-preparation"
	// actionExited asks whether an active visit's harness exited on its own
	// or at its deadline. An executor older than this action answers 404
	// invalid_request, and the client then reports no exit (ADR 0083).
	actionExited = "exited"
	// ActionRemoteOn and ActionRemoteOff switch an active visit's remote
	// control (ADR 0098), in this protocol and in the owner's. The owner's has
	// ActionRemoteWait too, which asks again whether it is on, and
	// ActionRemoteUndo, which ends a command that failed.
	ActionRemoteOn   = string(session.RemoteSwitchOn)
	ActionRemoteWait = string(session.RemoteWait)
	ActionRemoteOff  = string(session.RemoteSwitchOff)
	ActionRemoteUndo = string(session.RemoteUndo)
	// actionDialog asks what only the person could end and a stop begun now
	// would wait for. An executor older than this action answers 404
	// invalid_request, and the client then reports nothing (ADR 0099).
	actionDialog = "dialog"
	// actionLeavesOut asks what a save of the visit would leave out of its workspace. An
	// executor older than this action is answered for as for a dialog.
	actionLeavesOut = "leaves-out"
)

// RemoteAction is the action that switches remote control on or off.
func RemoteAction(on bool) string {
	if on {
		return ActionRemoteOn
	}
	return ActionRemoteOff
}

// How long the executor and its client take over each placement action (ADR
// 0036, amendment of 2026-11-16). A stop's graceful handoff lasts at most
// stopHandoffBound: it waits up to harness.NativeQuiesceWait for the
// conversation to keep and as long again for its turn (ADR 0035), then the
// supervisor waits harness.NativeQuitWait for the harness to exit after its
// quit, harness.NativeForcedStopWait after killing it, and
// harness.NativeQuiesceReplyGrace for its reply to be read.
// What follows (revoking the grant, the container ending, sealing usage,
// capturing and recording the checkpoint) gets stopSettleBound. The executor
// carries a stop on for StopBound after its request ends; the client waits
// answerMargin longer than an executor may take, so even an answer at the
// bound arrives.
const (
	stopHandoffBound = 2*harness.NativeQuiesceWait + harness.NativeQuitWait +
		harness.NativeForcedStopWait + harness.NativeQuiesceReplyGrace
	stopSettleBound = checkpoint.StopBudget + 2*time.Minute
	// StopBound is how long an executor carries one stop on, whether or not
	// its request is still there to read the answer.
	StopBound    = stopHandoffBound + stopSettleBound
	answerMargin = time.Minute
	// interactivePodWait is how long a preparation waits for an interactive
	// visit's Pod to run; sending and restoring its checkpoint gets five
	// minutes more.
	interactivePodWait = 2 * time.Minute
	prepareWait        = interactivePodWait + 5*time.Minute + answerMargin
	// abortWait covers the Pod's termination grace period, 30 seconds by
	// default, and sealing usage; for abort-preparation, the Kubernetes
	// placement's 30-second bound once it holds the visit's lock.
	abortWait = 2 * time.Minute
	stopWait  = StopBound + answerMargin
	// defaultTimeout bounds every other request, and the wait for an
	// attachment to be admitted. Exited is one of them: it reads the visit's
	// Pod.
	defaultTimeout = 45 * time.Second
	// ShutdownRequestGrace is how long an executor shutting down gives the
	// requests in flight before it closes their connections and drains the
	// stops it carries on, for up to StopBound and then DrainTail. An
	// executor Pod's terminationGracePeriodSeconds must exceed their sum for
	// a stop in flight at a rollout to finish.
	ShutdownRequestGrace = 10 * time.Second
	// DrainTail bounds the wait, after a drain interrupted the stops still
	// running, for them to let go of their locks.
	DrainTail = 15 * time.Second
)

// Code describes a stable transport outcome. Unavailable never means absence.
type Code string

const (
	CodeInvalid     Code = "invalid_request"
	CodeDenied      Code = "denied"
	CodeConflict    Code = "conflict"
	CodeExpired     Code = "expired"
	CodeUnsupported Code = "unsupported"
	CodeUnavailable Code = "unavailable"
	// CodeTurnPending is a stop still waiting for the native turn: nothing
	// changed, the writer runs with input gated and repeating the stop waits
	// again. Only a stop answers with it, together with what it waits for.
	CodeTurnPending Code = "turn_pending"
	// CodeRefused is a preparation the executor can never make: what the
	// launch would start from has ended, such as an AgentRun that failed
	// before its sandbox started. Repeating it never helps, so the home
	// ends the start (ADR 0067). Only a prepare answers with it, together
	// with the reason. A client older than it reads it as unavailable.
	CodeRefused Code = "refused"
	// CodeSessionsFull and CodeRetentionFull are a remote executor's owner
	// refusing to start or resume work because it keeps as many sessions,
	// or as many bytes, as it may. Nothing changed; removing sessions or
	// raising the bound makes room. Only the owner protocol uses them.
	CodeSessionsFull  Code = "sessions_full"
	CodeRetentionFull Code = "retention_full"
	// CodeExecutionsFull and CodeOperationsFull are a remote executor's owner
	// refusing a resume or stop because one session already has as many
	// executions, or bound owner operations, as it may. Nothing changed, and
	// repeating the request never helps.
	CodeExecutionsFull Code = "executions_full"
	CodeOperationsFull Code = "operations_full"
	// CodeDialogOpen is a remote executor's owner refusing to begin a stop
	// that would wait for the person, whose input it pauses: the agent shows
	// a dialog or a question. Nothing changed.
	CodeDialogOpen Code = "dialog_open"
)

// OwnerFull reports a remote executor's owner refusing work because a bound
// was reached: nothing changed, so the request is not repeated.
func OwnerFull(code Code) bool {
	return code == CodeSessionsFull || code == CodeRetentionFull || code == CodeExecutionsFull ||
		code == CodeOperationsFull
}

// Rejection marks a backend's known semantic refusal. Ordinary errors remain
// unavailable/unknown; callers cannot mistake a timeout for rejected activation.
type Rejection struct{ Code Code }

func (r *Rejection) Error() string { return "session profile: " + string(r.Code) }

// RemoteError preserves a server's explicit status and stable outcome.
// Transport, when set, is the local client's own failure to reach the server.
// It stays out of Error, which callers may relay, so only a trusted local
// caller such as the CLI shows it. Waiting is what a turn_pending stop waits
// for. Unrecognized is a well-formed outcome code this client does not know,
// reported as unavailable: the executor is probably newer than the client.
type RemoteError struct {
	Code         Code
	Status       int
	Transport    error
	Waiting      string
	Unrecognized Code
	// Reason is why a refused preparation can never be made.
	Reason string
}

func (r *RemoteError) Error() string {
	switch {
	case r.Code == CodeTurnPending:
		return (&harness.NativeTurnPending{Waiting: r.Waiting}).Error()
	case r.Code == CodeRefused:
		return fmt.Sprintf("session profile: %s (HTTP %d): %v", r.Code, r.Status, &session.StartRefused{Reason: r.Reason})
	case r.Status == 0:
		return fmt.Sprintf("session profile: %s (no HTTP response)", r.Code)
	case r.Unrecognized != "":
		return fmt.Sprintf("session profile: %s (HTTP %d): the cluster executor answered %q, an outcome this Sproozi "+
			"does not recognise; the executor is probably newer than this Sproozi, so update Sproozi and restart its "+
			"service (sproozi service stop, then sproozi service start)", r.Code, r.Status, r.Unrecognized)
	}
	return fmt.Sprintf("session profile: %s (HTTP %d)", r.Code, r.Status)
}

// Unwrap makes a turn_pending answer read as harness.ErrNativeTurnPending, so
// the coordinator keeps the stop pending exactly as it does for a local one,
// and a refused answer as session.StartRefused, so it ends the start as it
// does for a local refusal.
func (r *RemoteError) Unwrap() error {
	switch r.Code {
	case CodeTurnPending:
		return &harness.NativeTurnPending{Waiting: r.Waiting}
	case CodeRefused:
		return &session.StartRefused{Reason: r.Reason}
	}
	return nil
}

// knownCode reports an outcome code this version of the protocol defines.
func knownCode(c Code) bool {
	switch c {
	case CodeInvalid, CodeDenied, CodeConflict, CodeExpired, CodeUnsupported, CodeUnavailable, CodeTurnPending, CodeRefused:
		return true
	}
	return false
}

// unrecognized reads a failure answer whose outcome code this client does not
// know. Only a well-formed code (at most 32 lowercase letters and
// underscores) is reported, as unavailable; anything else returns nil.
func unrecognized(data []byte, status int) *RemoteError {
	var answer struct {
		Version int  `json:"version"`
		Error   Code `json:"error"`
	}
	if json.Unmarshal(data, &answer) != nil || answer.Version != protocolVersion || knownCode(answer.Error) ||
		len(answer.Error) == 0 || len(answer.Error) > 32 || strings.Trim(string(answer.Error), "abcdefghijklmnopqrstuvwxyz_") != "" {
		return nil
	}
	return &RemoteError{Code: CodeUnavailable, Status: status, Unrecognized: answer.Error}
}

type request struct {
	Version     int                  `json:"version"`
	Launch      session.Launch       `json:"launch"`
	Incarnation *session.Incarnation `json:"incarnation,omitempty"`
	Checkpoint  []byte               `json:"checkpoint,omitempty"`
	// Profile is the archive a prepared launch names by ProfileDigest.
	Profile []byte `json:"profile,omitempty"`
}
type observation struct {
	Launch      session.Launch         `json:"launch"`
	Incarnation session.Incarnation    `json:"incarnation"`
	State       session.PlacementState `json:"state"`
	Stopped     *session.Stopped       `json:"stopped,omitempty"`
}

// Description is what a remote executor states about itself: the placement
// name launches must carry, its harness and its checkpoint byte limit.
type Description struct {
	Placement          string             `json:"placement"`
	Harness            harness.NativeKind `json:"harness"`
	MaxCheckpointBytes int64              `json:"maxCheckpointBytes"`
	// SavedSessions is the newest form of a saved session that it can start from
	// (checkpoint.FormatVersion). One before 0.4.0 states none.
	SavedSessions int `json:"savedSessions,omitempty"`
}

// AdmitStart refuses an executor that can't start a session of this release. It can
// still stop one that runs there, and hand one over.
func (d Description) AdmitStart() error {
	if d.SavedSessions >= checkpoint.FormatVersion {
		return nil
	}
	return &session.StartRefused{Reason: "the cluster's executor is older than 0.4.0 and can't start a session of this " +
		"release; have its administrator update it, then try again"}
}

type response struct {
	Version     int                  `json:"version"`
	Executor    *Description         `json:"executor,omitempty"`
	Incarnation *session.Incarnation `json:"incarnation,omitempty"`
	Observation *observation         `json:"observation,omitempty"`
	Stopped     *session.Stopped     `json:"stopped,omitempty"`
	Checkpoint  []byte               `json:"checkpoint,omitempty"`
	Error       Code                 `json:"error,omitempty"`
	// Exited is an exited answer's report that the visit's harness ended
	// without a stop, and nothing else.
	Exited bool `json:"exited,omitempty"`
	// Remote answers a remote-control action.
	Remote *harness.RemoteStatus `json:"remote,omitempty"`
	// Waiting is what a turn_pending stop waits for, or what a dialog answer
	// says a stop would, and nothing else.
	Waiting string `json:"waiting,omitempty"`
	// LeavesOut is a leaves-out answer, and nothing else.
	LeavesOut *workspace.Omissions `json:"leavesOut,omitempty"`
	// Reason is why a refused preparation can never be made, and nothing
	// else.
	Reason string `json:"reason,omitempty"`
}

func bodyLimit(max int64) (int64, error) {
	if max < 1 || max > maxArtifactLimit {
		return 0, errors.New("profile: invalid checkpoint byte limit")
	}
	return ((max+2)/3)*4 + agentprofile.EncodedArchiveBytes + metadataLimit, nil
}
func strictDecode(data []byte, target any) error {
	if err := strictjson.Decode(data, 12, target); err != nil {
		return fmt.Errorf("profile: %w", err)
	}
	return nil
}
func validID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}
func validName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
func validDigest(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == 32 && value == strings.ToLower(value)
}
func validateLaunch(l session.Launch) error {
	if err := workspace.ValidateIgnoredPaths(l.IncludeIgnored); err != nil {
		return err
	}
	if l.Harness.Validate() != nil || !validID(l.ExecutionID) || !validID(l.OperationID) || !validID(l.AllocationID) || l.ThreadID != "" && !validID(l.ThreadID) || l.Epoch == 0 || !validName(l.Placement) || !validDigest(l.InstructionDigest) || !validDigest(l.CheckpointDigest) || len(l.Allowances) == 0 || len(l.Allowances) > 32 ||
		l.ProfileDigest != "" && !agentprofile.ValidDigest(l.ProfileDigest) {
		return errors.New("profile: invalid launch")
	}
	if l.RemoteName != "" && !harness.ValidRemoteName(l.RemoteName) {
		return errors.New("profile: invalid remote control name")
	}
	if len(l.HarnessArgs) != 0 {
		// Harness arguments apply to local Docker visits only.
		return errors.New("profile: harness arguments are not supported on cluster placements")
	}
	for capability, a := range l.Allowances {
		// A wire launch carries remaining allowances, so a limit is valid
		// or exhausted (ADR 0051); admission then refuses an exhausted one.
		if !validName(capability) || !a.Units.Valid() && !a.Units.Exhausted() || !a.CostMicros.Valid() && !a.CostMicros.Exhausted() {
			return errors.New("profile: invalid allowance")
		}
	}
	return nil
}
func incarnationValid(i session.Incarnation) bool {
	return validName(i.ExecutionID) && validName(i.ResourceUID)
}
func sameLaunch(a, b session.Launch) bool {
	a.Deadline = a.Deadline.UTC()
	b.Deadline = b.Deadline.UTC()
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}
func ensureAlive(at time.Time) error {
	if deadline.At(at).Passed(time.Now()) {
		return &Rejection{Code: CodeExpired}
	}
	return nil
}
