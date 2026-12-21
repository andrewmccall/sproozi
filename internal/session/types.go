// Package session owns the trusted home journal and sequential placement escrow.
// Native checkpoints are continuity data; placement observations and sealed
// receipts independently establish stopped writers and consumed authority.
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/workspace"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
)

// TerminalPlacement attaches the fixed native terminal protocol to an exact
// admitted incarnation. Closing an attachment does not stop its native writer.
type TerminalPlacement interface {
	Attach(context.Context, Launch, Incarnation, io.Reader, io.Writer) error
}

// Limit distinguishes an exhausted bounded allowance from an unbounded one.
type Limit struct {
	Bounded bool  `json:"bounded"`
	Value   int64 `json:"value"`
}

// Allowance carries independently bounded token/request units and dollar micros.
type Allowance struct {
	Units      Limit `json:"units"`
	CostMicros Limit `json:"costMicros"`
}

// Valid is the one validity rule for a configured limit (ADR 0051): a
// positive bound, or no bound with a zero value. Every layer that checks a
// limit calls it. A bound of 0 is never configured; to forbid a capability
// an administrator leaves its allowance out.
func (l Limit) Valid() bool { return l.Value >= 0 && l.Bounded == (l.Value > 0) }

// Exhausted reports a bounded zero: an allowance spent to its bound, with
// nothing of this limit left. It is legitimate only where remaining
// allowances are carried, a journal entry and a wire launch, whose checks
// accept Valid() || Exhausted(). The executor's profile.NewHandler accepts
// one too, behind a configuration load that refuses it.
func (l Limit) Exhausted() bool { return l.Bounded && l.Value == 0 }

// Fits is the one fit rule for a limit: l asks for no more than ceiling
// allows. Anything fits under no bound; under a bound, only a bound no larger.
func (l Limit) Fits(ceiling Limit) bool {
	return !ceiling.Bounded || l.Bounded && l.Value <= ceiling.Value
}

// Valid reports an allowance a session may receive for capability: each
// limit is a positive bound or none. Only model inference may run without a
// unit bound (ADR 0051); every other capability counts its calls against one.
func (a Allowance) Valid(capability api.CapabilityKind) bool {
	return a.Units.Valid() && a.CostMicros.Valid() && (a.Units.Bounded || capability == api.CapabilityModelInference)
}

// Launch is immutable trusted placement intent. Checkpoint contents grant none of it.
// A visit started from the execution's retained Git workspace has neither
// ThreadID nor CheckpointDigest: the placement observes the genuine native
// thread during the visit and reports it in Stopped.ThreadID. That is the
// first visit, or a later one while no visit has kept a conversation. No layer
// rewrites a Launch.
type Launch struct {
	Harness harness.NativeKind `json:"harness"`
	// ExecutionID is the public executionId. Its wire name predates the split
	// between durable sessions and their executions.
	ExecutionID       string               `json:"sessionId"`
	OperationID       string               `json:"operationId"`
	AllocationID      string               `json:"allocationId"`
	Epoch             uint64               `json:"epoch"`
	Placement         string               `json:"placement"`
	ThreadID          string               `json:"threadId"`
	Task              string               `json:"task,omitempty"`
	InstructionDigest string               `json:"instructionDigest"`
	Deadline          time.Time            `json:"deadline,omitzero"`
	Allowances        map[string]Allowance `json:"allowances"`
	CheckpointDigest  string               `json:"checkpointDigest"`
	IncludeIgnored    []string             `json:"includeIgnored,omitempty"`
	// HarnessArgs are the user's own harness arguments for the execution,
	// the same on every visit. They are not session identity: a later
	// execution of the session chooses its own.
	HarnessArgs []string `json:"harnessArgs,omitempty"`
	// ProfileDigest names the user's profile archive for this visit. Docker
	// mounts the live folder instead; remote placements store the archive.
	ProfileDigest string `json:"profileDigest,omitempty"`
	// Login names the login store a harness that signs in itself uses, the
	// same at every placement (ADR 0049). Empty is harness.DefaultLogin.
	Login string `json:"login,omitempty"`
	// RemoteName lets the visit's remote control be switched on and is the
	// session's name in the harness vendor's list (ADR 0098), the same on
	// every visit. Empty for a task. Each placement still decides whether it
	// offers remote control.
	RemoteName string `json:"remoteName,omitempty"`
}

// Incarnation identifies exact resources, rather than a reusable execution name.
type Incarnation struct {
	ExecutionID string `json:"executionId"`
	ResourceUID string `json:"resourceUid"`
}

// Receipt comes directly from the trusted placement after atomic accounting seal.
// Usage includes outstanding reservations and covers every granted capability.
type Receipt struct {
	Launch      Launch                         `json:"launch"`
	Incarnation Incarnation                    `json:"incarnation"`
	Usage       map[string]budget.TrustedUsage `json:"usage"`
}

// Stopped separates the independently observed writer fence from accounting.
// Nil Receipt means usage is unknown and all allowance stays encumbered.
// Launch and Receipt.Launch are the exact launch the visit started from.
// ThreadID is the native thread the visit's stop kept: a first visit's, or the
// one the person moved to, as with /clear. A placement may omit it when it
// equals Launch.ThreadID. It is empty for a visit from the
// retained workspace only when the visit was cancelled before its thread was
// observed, or stopped turnless: with no native conversation to keep, so with
// no Checkpoint either.
type Stopped struct {
	// Exit is set when the harness exited on its own before a stop asked it
	// to. Such a stop keeps the previous checkpoint unless it captured a
	// completed conversation.
	Exit             *Exit       `json:"exit,omitempty"`
	Launch           Launch      `json:"launch"`
	Incarnation      Incarnation `json:"incarnation"`
	ActualStopped    bool        `json:"actualStopped"`
	ThreadID         string      `json:"threadId,omitempty"`
	Receipt          *Receipt    `json:"receipt,omitempty"`
	Checkpoint       []byte      `json:"-"`
	CheckpointDigest string      `json:"checkpointDigest"`
}

// Lost is what an exit could not save.
type Lost string

const (
	// LostConversation: the conversation that was open can't be opened again, or
	// isn't known. The visit's files and every conversation's are saved.
	LostConversation Lost = "conversation"
	// LostAll: nothing the visit did was saved.
	LostAll Lost = "all"
)

// Exit describes a harness that ended without a graceful stop: its exit code,
// the last lines of its terminal, a bounded diagnostic from the workload, and
// why it ended.
type Exit struct {
	Code   int    `json:"code"`
	Output string `json:"output,omitempty"`
	// Deadline records that the harness ended at or after the execution's
	// deadline, which stops it, so its code is no failure of the agent.
	Deadline bool `json:"deadline,omitempty"`
	// Cause is why the supervisor reports the harness ended. Empty means no
	// report was read, and the code alone describes the exit.
	Cause harness.NativeExitCause `json:"cause,omitempty"`
	// Lost is set when an interactive visit's work was not all saved, or may not
	// have been, and when a capture was refused, also after a graceful stop
	// (CouldNotSave). Executors older than it never set it.
	Lost Lost `json:"lost,omitempty"`
}

// Failed reports an exit that is the agent's own failure: a nonzero code
// from a harness that exited by itself before its deadline. A harness the
// supervisor stopped is not one.
func (e *Exit) Failed() bool {
	return e != nil && e.Code != 0 && !e.Deadline && (e.Cause == "" || e.Cause == harness.NativeExitSelf)
}

// ExitOutputMax bounds Exit.Output.
const ExitOutputMax = 4096

// PlacementState distinguishes an absent keyed operation from an unreachable one.
type PlacementState string

const (
	PlacementAbsent PlacementState = "absent"
	// Preparing is retained incomplete intent, with an exact incarnation only
	// once observed. It grants neither successful restore nor activation.
	PlacementPreparing PlacementState = "preparing"
	PlacementPrepared  PlacementState = "prepared"
	PlacementActive    PlacementState = "active"
	PlacementStopped   PlacementState = "stopped"
	PlacementUnknown   PlacementState = "unknown"
)

// Observation is returned for the retained operation/allocation, never just a name.
type Observation struct {
	Launch      Launch
	Incarnation Incarnation
	State       PlacementState
	Stopped     *Stopped
}

// ErrUsageUnsealed reports that a placement proved the exact writer stopped but
// could not seal its usage. The allocation stays encumbered; retrying Stop
// repeats only the seal and capture, never the native handoff.
var ErrUsageUnsealed = errors.New("session: writer stopped but usage is not sealed")

// ErrSaveFailed reports that a placement proved the exact writer stopped and sealed
// its usage, but could not save its work yet. Nothing is unknown: the session stays
// stopping, and repeating the stop saves again.
var ErrSaveFailed = errors.New("session: the agent is stopped, but its work is not saved yet; stop again to go on")

// ErrRecordContradicted matches a placement refusing to start or extend
// work because what it retains about the visit contradicts itself or the
// placement's other records (ADR 0066). Retrying never helps; stopping or
// cancelling the session ends the visit.
var ErrRecordContradicted = errors.New("session: the placement's record of the visit contradicts itself; stop or cancel the session")

// RecordContradiction is an ErrRecordContradicted error that can state the
// contradiction alone, without the errors it is wrapped in, for a problem
// its session's owner reads.
type RecordContradiction interface {
	error
	Contradiction() string
}

// UnprovenEnd is a placement's failure to show that nothing runs for a
// launch whose cause only an administrator can settle, such as a run an
// administrator replaced. UnprovenEnd states that cause, and what to check,
// alone, without the errors it is wrapped in, for a problem its session's
// owner reads (ADR 0067).
type UnprovenEnd interface {
	error
	UnprovenEnd() string
}

// ErrRecoveryRequired matches a refusal of a new move or stop because an
// earlier one on the same execution must be recovered or cancelled first.
var ErrRecoveryRequired = errors.New("session: recovery required")

type recoveryRequired string

func (e recoveryRequired) Error() string        { return string(e) }
func (e recoveryRequired) Is(target error) bool { return target == ErrRecoveryRequired }

// ErrStopPending refuses a move while a stop of the same execution is still
// in progress. Repeating the stop continues it.
var ErrStopPending = errors.New("session: a stop is still in progress")

// ErrSessionCancelled refuses a move or stop of an execution whose
// cancellation has finished. Nothing can start it again.
var ErrSessionCancelled = errors.New("session: session cancelled")

// ErrCancellationUnfinished refuses a move or stop of an execution whose
// cancellation has not yet proved the writer stopped and its usage sealed.
// Recover finishes it.
var ErrCancellationUnfinished = errors.New("session: cancellation unfinished")

// ErrStartEnded reports that the coordinator ended a move or first visit
// before its destination became active, without a new visit: its deadline
// passed (ErrDeadlinePassed), or its placement refused it for good
// (ErrStartRefused). The execution is idle with its last checkpoint, and a
// new execution continues it (ADRs 0060 and 0067).
var ErrStartEnded = errors.New("session: the start ended before its destination became active; " +
	"it is stopped with its last checkpoint")

// startEnded is a reason ErrStartEnded matches.
type startEnded string

func (e startEnded) Error() string        { return string(e) }
func (e startEnded) Is(target error) bool { return target == ErrStartEnded }

// ErrDeadlinePassed reports that the execution's deadline passed before a
// move or first visit made its destination active. The coordinator ended
// that operation without a new visit, so the execution is idle with its last
// checkpoint; a new execution continues it (ADR 0060). A move of an idle
// execution whose deadline passed is refused with it too.
var ErrDeadlinePassed error = startEnded("session: the execution's deadline passed before it started at its destination; " +
	"it is stopped with its last checkpoint")

// ErrStartRefused reports that a placement can never prepare a launch: what
// it would start from has ended, such as a Kubernetes AgentRun that failed
// before its sandbox existed. Repeating Prepare meets the same refusal, so
// the coordinator ends the start as it ends one its deadline overtook (ADR
// 0067). StartRefused carries the placement's reason.
var ErrStartRefused = errors.New("session: the placement can never start it")

// reasonSpent is the reason of the coordinator's own refusal of a start
// whose allowance is spent. Repeating it meets the same refusal until a new
// execution brings a fresh allowance, so the start ends as a placement's
// refusal ends it (ADR 0067).
const reasonSpent = "its allowance is spent"

// refusedSpent is the coordinator's refusal of a start whose allowance is
// spent.
func refusedSpent() *StartRefused { return &StartRefused{Reason: reasonSpent, spent: true} }

// reasonMax bounds a refusal's reason, which a placement takes from a
// controller's status and which crosses the placement protocol.
const reasonMax = 512

// StartRefused is a placement's refusal of a launch it can never prepare,
// or the coordinator's of one whose allowance is spent, with its reason in
// plain text. Ended marks the coordinator's report that
// it then ended the start, which ErrStartEnded also matches.
type StartRefused struct {
	Reason string
	// Here marks this machine's own refusal: continuing on this machine is what
	// it refused, so its reply names putting the reason right and resume instead.
	Here  bool
	Ended bool
	// spent marks the coordinator's refusal, not a placement's.
	spent bool
}

// RefusalReason is s as one bounded line of printable text: what a refusal
// may carry.
func RefusalReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= reasonMax {
		return s
	}
	cut := reasonMax - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func (e *StartRefused) Error() string {
	message := ErrStartRefused.Error()
	switch {
	case e.spent:
		message = "session: it can never start, because " + reasonSpent
	case e.Reason != "":
		message += ": " + e.Reason
	}
	if e.Ended {
		message += "; it is stopped with its last checkpoint"
	}
	return message
}

func (e *StartRefused) Is(target error) bool {
	return target == ErrStartRefused || e.Ended && target == ErrStartEnded
}

// ErrEndUnproven reports that the deadline passed before a move or first
// visit made its destination active, but the placement has not yet shown
// that nothing runs or can start there, so the operation was not ended and
// nothing was recorded (ADR 0060). Repeating the request tries again once the
// placement is reachable; cancellation ends the execution if it never can.
var ErrEndUnproven = errors.New("session: the placement has not shown that nothing runs at the destination")

// pendingRecovery is the refusal for a new move or stop while the record's
// pending operation is unfinished. It names that operation: the first visit's
// start (or resume), a move, or a stop.
func pendingRecovery(r Record) error {
	if last := len(r.Operations) - 1; last >= 0 && r.Operations[last].ID == r.PendingOperation && r.Operations[last].Finalize {
		return ErrStopPending
	}
	kind := "move"
	for i, op := range r.Operations {
		if op.ID != r.PendingOperation {
			continue
		}
		switch {
		case i == 0 && r.ThreadID == "":
			kind = "start"
		case i == 0:
			kind = "resume"
		case op.Finalize:
			kind = "stop"
		}
	}
	return recoveryRequired("session: previous " + kind + " requires recovery")
}

// cancelled is the refusal for a move or stop of a cancelled record.
func cancelled(r Record) error {
	if r.Phase == PhaseCancelled {
		return ErrSessionCancelled
	}
	return ErrCancellationUnfinished
}

// Placement must retain exact intent on retries. Prepare is inert, Activate is
// idempotent for its incarnation, and Stop retains an immutable sealed receipt.
// Inspect errors/unknown observations cannot be converted into absence or zero.
//
// Stop has exactly three outcomes:
//   - nil error: the writer is fenced, Receipt is sealed and Checkpoint is
//     captured. A turnless visit from the retained workspace returns no
//     ThreadID and no Checkpoint: it had no native conversation to keep.
//     An interactive one returns its files as Workspace.
//   - an error wrapping ErrUsageUnsealed: Stopped reports ActualStopped with a
//     nil Receipt. The writer is fenced; only accounting is unknown.
//   - any other error: whether the writer stopped is unknown.
//
// Abort reports a fenced writer as PlacementStopped; a nil Stopped.Receipt
// there likewise means the writer stopped but its usage is not sealed.
type Placement interface {
	// Prepare restores the input inertly: the checkpoint named by
	// Launch.CheckpointDigest, or a captured Git workspace when it is empty.
	Prepare(context.Context, Launch, []byte) (Incarnation, error)
	Activate(context.Context, Launch, Incarnation) error
	Stop(context.Context, Launch, Incarnation) (Stopped, error)
	Inspect(context.Context, Launch) (Observation, error)
	// Abort revokes first and forcibly stops; a fresh checkpoint is optional.
	Abort(context.Context, Launch, Incarnation) (Observation, error)
}

// PreparationAborter is implemented by placements that can fence a preparation
// which never reported an incarnation, without inspecting or resuming it.
// Cancellation uses it in place of Inspect for such a pending visit.
type PreparationAborter interface {
	AbortPreparation(context.Context, Launch) error
}

// ExitObserver is implemented by placements that can tell when an active
// visit's harness exited on its own or at its deadline, without a stop being
// requested. Stopping such a visit reports the exit.
type ExitObserver interface {
	Exited(context.Context, Launch, Incarnation) (bool, error)
}

// RemoteController is implemented by placements that can switch an active
// visit's remote control on and off (ADR 0098). Both are safe to repeat:
// switching on reports where the connection stands, and switching off makes
// the gateway refuse the vendor's requests again whatever the harness does.
type RemoteController interface {
	Remote(ctx context.Context, l Launch, i Incarnation, on bool) (harness.RemoteStatus, error)
}

// DialogObserver is implemented by placements that can tell, before a stop
// begins, that only the person could end what it would wait for: an open
// dialog, or the agent's question. OpenDialog names that, or is empty.
type DialogObserver interface {
	OpenDialog(context.Context, Launch, Incarnation) (string, error)
}

// StopChecker is implemented by placements that can tell, before a stop begins, that
// they could not carry it out, as when what the visit runs on isn't what they made.
// CannotStop is then a *CannotStop; it is nil when the stop can begin or the visit
// can't be asked.
type StopChecker interface {
	CannotStop(context.Context, Launch, Incarnation) error
}

// CannotStop is a stop or move its placement could not carry out, found before it
// stopped or changed anything: the agent runs on as it was, with the session's last
// save. Repeating it unchanged cannot help.
type CannotStop struct{ Cause error }

func (e *CannotStop) Error() string {
	return fmt.Sprintf("nothing was stopped or changed, and the session runs on with its last save: %v", e.Cause)
}

func (e *CannotStop) Unwrap() error { return e.Cause }

// OmissionObserver is implemented by placements that can tell, while a visit's agent
// still runs, what of its workspace a save would leave out. LeavesOut is nil when that
// is nothing, or when the visit can't be asked.
type OmissionObserver interface {
	LeavesOut(context.Context, Launch, Incarnation) (*workspace.Omissions, error)
}

// Checkpoint identifies a committed private file within the coordinator directory.
type Checkpoint struct {
	Metadata checkpoint.Metadata `json:"metadata"`
	Path     string              `json:"path"`
}

// Visit keeps immutable intent and receipts after the allocation is released.
type Visit struct {
	// Exit is set when the visit ended because its harness exited on its own.
	Exit             *Exit       `json:"exit,omitempty"`
	CheckpointDigest string      `json:"checkpointDigest"`
	ActualStopped    bool        `json:"actualStopped"`
	Launch           Launch      `json:"launch"`
	Incarnation      Incarnation `json:"incarnation"`
	Receipt          *Receipt    `json:"receipt,omitempty"`
	// Remote: a person switched remote control on for this active visit
	// (Coordinator.SwitchRemote).
	Remote bool `json:"remote,omitempty"`
	// RemoteCommand is the command that switched it on, until another learns that
	// it is on.
	RemoteCommand string `json:"remoteCommand,omitempty"`
}

// Stage is the next step of an operation. Done stages are terminal.
type Stage string

const (
	stagePrepare  Stage = "prepare"
	stageActivate Stage = "activate"
	stageStop     Stage = "stop"
	stageComplete Stage = "complete"
	// stageCancelled ends an operation without its destination becoming
	// active: cancellation intent carried it out, or, in a record without
	// that intent, its deadline passed first (ADR 0060).
	stageCancelled Stage = "cancelled"
)

// Operation is the durable move intent. Recovery uses its same allocation and epoch.
type Operation struct {
	ID          string       `json:"id"`
	Destination string       `json:"destination"`
	Finalize    bool         `json:"finalize,omitempty"`
	Launch      *Launch      `json:"launch,omitempty"`
	Incarnation *Incarnation `json:"incarnation,omitempty"`
	Stage       Stage        `json:"stage"`
}

func (o Operation) done() bool { return o.Stage == stageComplete || o.Stage == stageCancelled }

// Record is one execution: a bounded period of work with one deadline and
// allowance, from its first visit through every move. It is a read-only caller
// snapshot; mutations go through Coordinator.
//
// The first operation starts the first visit. Its input is the committed
// Checkpoint when the execution resumes a conversation, or the retained Git
// Workspace for a new one; ThreadID and Checkpoint are then empty until a
// stop binds the genuine thread. Each later stop sets both to the conversation
// it kept. A turnless stop keeps neither, so the next visit starts a new
// conversation from the retained workspace, which then has the files it left. Session names the durable session that
// owns the execution; it is empty when the execution is the session itself.
// PendingOperation names the one unfinished operation, always the last one.
type Record struct {
	Harness harness.NativeKind `json:"harness"`
	Version int                `json:"version"`
	// ID is the public executionId.
	ID                string   `json:"id"`
	Session           string   `json:"session,omitempty"`
	ThreadID          string   `json:"threadId,omitempty"`
	Workspace         string   `json:"workspace,omitempty"`
	InstructionDigest string   `json:"instructionDigest"`
	IncludeIgnored    []string `json:"includeIgnored,omitempty"`
	HarnessArgs       []string `json:"harnessArgs,omitempty"`
	// Login is the named login every visit signs in with (ADR 0049).
	Login            string               `json:"login,omitempty"`
	RemoteName       string               `json:"remoteName,omitempty"`
	Deadline         time.Time            `json:"deadline,omitzero"`
	Ceiling          map[string]Allowance `json:"ceiling"`
	Remaining        map[string]Allowance `json:"remaining"`
	Checkpoint       Checkpoint           `json:"checkpoint"`
	Phase            Phase                `json:"phase"`
	Epoch            uint64               `json:"epoch"`
	Active           *Visit               `json:"active,omitempty"`
	Visits           []Visit              `json:"visits"`
	Operations       []Operation          `json:"operations"`
	PendingOperation string               `json:"pendingOperation,omitempty"`
	CancelOperation  string               `json:"cancelOperation,omitempty"`
}

// StartAdmitter is a placement that can tell before anything is created or stopped
// for a start that it could never prepare one, as when what it runs is from an
// earlier release. The error is then a StartRefused whose reason names the fix.
type StartAdmitter interface {
	AdmitStart(ctx context.Context) error
}
