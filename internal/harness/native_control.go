package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/andrewmccall/sproozi/internal/deadline"
)

// NativeOp names one fixed operation of the private native supervisor. The
// same names are command arguments to native-session and reply operations.
type NativeOp string

const (
	NativeConfigure NativeOp = "configure"
	NativeActivate  NativeOp = "activate"
	NativeStatus    NativeOp = "status"
	NativeGate      NativeOp = "gate"
	NativeQuiesce   NativeOp = "quiesce"
	NativeAttach    NativeOp = "attach"
)

// NativeState is the supervisor's own lifecycle state. It is a workload
// observation and is independent of any placement's journal phases.
type NativeState string

const (
	NativeUnconfigured NativeState = "unconfigured"
	NativePrepared     NativeState = "prepared"
	NativeActive       NativeState = "active"
	NativeStopping     NativeState = "stopping"
	NativeStopped      NativeState = "stopped"
)

// NativeReply is the private native supervisor reply. It is a workload
// observation, never a physical writer fence or accounting receipt.
type NativeReply struct {
	Op         NativeOp          `json:"op"`
	Error      string            `json:"error,omitempty"`
	State      NativeState       `json:"state,omitempty"`
	PID        int               `json:"pid,omitempty"`
	ThreadID   string            `json:"threadId,omitempty"`
	TurnID     string            `json:"turnId,omitempty"`
	Data       []byte            `json:"data,omitempty"`
	Cursor     uint64            `json:"cursor,omitempty"`
	Gap        bool              `json:"gap,omitempty"`
	Written    int               `json:"written,omitempty"`
	Exit       *NativeExit       `json:"exit,omitempty"`
	Completion *NativeCompletion `json:"completion,omitempty"`
	// Turnless reports, once input is gated and has settled, that a first
	// visit has no native conversation to keep: no turn ever started, or
	// its only turn ended without completing. Quiesce then stops the
	// harness without one. An active status reply carries it for a first
	// interactive visit a stop begun now would find so.
	Turnless bool `json:"turnless,omitempty"`
	// Waiting says, while a graceful stop waits for the native turn, what it
	// waits for. A quiesce reply with it stopped waiting without stopping the
	// harness, which keeps running with input gated. An active status reply
	// carries it when a stop begun now would wait for the person, whose input
	// the stop itself pauses: an open dialog, or the agent's question.
	Waiting string `json:"waiting,omitempty"`
}

// NativeQuiesceWait bounds each graceful wait for a native turn to end:
// observing the first visit's thread, and the supervisor's quiesce. When it
// passes the stop reports what it waits for instead of waiting silently.
const NativeQuiesceWait = 2 * time.Minute

// NativeCheckWait bounds the check, before a stop ends the harness, that its
// work can be saved. The sandbox controls what is checked, so a check that
// takes longer is left out.
const NativeCheckWait = 30 * time.Second

// The supervisor's other bounds on a graceful stop, which a placement's own
// bounds must cover (ADR 0035): the wait for the harness to exit after its
// quit, the wait after killing one that did not, and how long a stopped
// supervisor waits for its reply to be read before it exits.
const (
	NativeQuitWait          = 30 * time.Second
	NativeForcedStopWait    = 3 * time.Second
	NativeQuiesceReplyGrace = 10 * time.Second
)

// ErrNativeTurnPending reports a graceful stop that gave up waiting for the
// native turn. Nothing changed: the writer still runs with input gated, and
// repeating the stop waits again.
var ErrNativeTurnPending = errors.New("the stop is still waiting")

// NativeTurnPending is ErrNativeTurnPending naming what the stop waits for,
// such as "the current Codex turn to complete".
type NativeTurnPending struct{ Waiting string }

func (e *NativeTurnPending) Error() string {
	return fmt.Sprintf("%v for %s", ErrNativeTurnPending, e.Waiting)
}

// Is makes errors.Is(err, ErrNativeTurnPending) hold.
func (e *NativeTurnPending) Is(target error) bool { return target == ErrNativeTurnPending }

// ErrNativeDialogOpen refuses a stop before it begins, because only the person
// can end what it would wait for and the stop would pause their input. Nothing
// changed: the session runs on and still takes input.
var ErrNativeDialogOpen = errors.New("the stop was not started")

// NativeDialogOpen is ErrNativeDialogOpen naming what the stop would wait for,
// such as "an open Claude Code dialog to be closed".
type NativeDialogOpen struct{ Waiting string }

func (e *NativeDialogOpen) Error() string {
	return fmt.Sprintf("%v: it would wait for %s", ErrNativeDialogOpen, e.Waiting)
}

// Is makes errors.Is(err, ErrNativeDialogOpen) hold.
func (e *NativeDialogOpen) Is(target error) bool { return target == ErrNativeDialogOpen }

// nativeWaitingMax bounds what a reply says a stop waits for.
const nativeWaitingMax = 160

// genericNativeWaiting stands in for a waiting description that is not plain,
// bounded text.
const genericNativeWaiting = "the native turn to complete"

// NativeWaiting is s when it is plain printable text within nativeWaitingMax
// bytes, and a generic description otherwise. s comes from a socket the
// harness can serve, and a person reads it.
func NativeWaiting(s string) string {
	if s == "" || len(s) > nativeWaitingMax || !utf8.ValidString(s) ||
		strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return genericNativeWaiting
	}
	return s
}

// NativeExit is the supervisor's process exit observation, not a container fence.
type NativeExit struct {
	Code   int
	Reason string
}

// NativeCompletion contains bounded Claude observer diagnostics only.
type NativeCompletion struct {
	Started          bool   `json:"started"`
	Completed        bool   `json:"completed"`
	PendingTools     int    `json:"pendingTools"`
	PromptGeneration uint64 `json:"promptGeneration"`
	InputGeneration  uint64 `json:"inputGeneration"`
	LastEvent        string `json:"lastEvent,omitempty"`
	Rejected         string `json:"rejected,omitempty"`
	Observation      string `json:"observation"`
}

func DecodeNativeReply(data []byte, op NativeOp, state NativeState, thread string) (NativeReply, error) {
	reply, err := decodeNativeReply(data, op, state)
	if err != nil {
		return NativeReply{}, err
	}
	if reply.ThreadID != thread {
		return NativeReply{}, errors.New("native thread identity mismatch")
	}
	return reply, nil
}

// DecodeInitialNativeReply allows an initially unbound UUID only until the
// trusted owner has bound a genuine native UUID. Replies cannot replace it.
func DecodeInitialNativeReply(data []byte, op NativeOp, state NativeState, bound string) (NativeReply, error) {
	reply, err := decodeNativeReply(data, op, state)
	if err != nil {
		return NativeReply{}, err
	}
	if reply.ThreadID != "" && !codexThreadID.MatchString(reply.ThreadID) || bound != "" && reply.ThreadID != bound {
		return NativeReply{}, errors.New("initial native thread identity mismatch")
	}
	return reply, nil
}

func decodeNativeReply(data []byte, op NativeOp, state NativeState) (NativeReply, error) {
	var reply NativeReply
	if len(data) == 0 || len(data) > 64<<10 {
		return reply, errors.New("native reply exceeds bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&reply); err != nil {
		return NativeReply{}, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return NativeReply{}, errors.New("native reply has trailing JSON")
	}
	if reply.Op != op || reply.State != state || reply.Error != "" {
		return NativeReply{}, errors.New("native operation was not acknowledged")
	}
	if reply.Waiting != "" {
		reply.Waiting = NativeWaiting(reply.Waiting)
	}
	return reply, nil
}

// NativeControl runs one fixed supervisor operation on the exact admitted
// writer and returns its raw reply. Each placement supplies its own transport.
type NativeControl func(context.Context, NativeOp) ([]byte, error)

// ErrQuiesceUnacknowledged reports that the quiesce request itself failed. The
// native turn may still have completed; only a backend's physical observation
// of the stopped writer can resolve it, and Claude never accepts that shortcut.
var ErrQuiesceUnacknowledged = errors.New("native quiesce reply unavailable")

// NativeDialog asks the supervisor of a running visit what only its person can
// end and a stop begun now would wait for. It is empty when there is nothing,
// and for a supervisor that doesn't say.
func NativeDialog(ctx context.Context, control NativeControl) (string, error) {
	status, err := activeStatus(ctx, control)
	return status.Waiting, err
}

// NativeTurnless asks the supervisor of a running visit whether it has no
// native conversation a stop begun now would keep. It is false for a
// supervisor that doesn't say.
func NativeTurnless(ctx context.Context, control NativeControl) (bool, error) {
	status, err := activeStatus(ctx, control)
	return status.Turnless, err
}

func activeStatus(ctx context.Context, control NativeControl) (NativeReply, error) {
	output, err := control(ctx, NativeStatus)
	if err != nil {
		return NativeReply{}, err
	}
	return decodeNativeReply(output, NativeStatus, NativeActive)
}

// QuiesceNative is the shared graceful handoff: gate new input, wait for the
// conversation the stop keeps and bind it when it is not thread, then stop the
// harness. That conversation is the one the person was looking at, which a
// command such as /clear can have changed since the launch (ADR 0099); with
// input gated it no longer changes. bind records it with the trusted owner
// before quiesce reports it, so a lost reply can't keep another. It only names
// a conversation in the visit's own home, and grants nothing. The returned
// thread is the bound native UUID.
//
// ready, which may be nil, hears that conversation once it is bound, while the
// harness still runs. Its error leaves the harness running and is returned.
//
// A first visit whose supervisor reports it turnless has no conversation to
// bind or keep: quiesce stops its harness and QuiesceNative returns an empty
// thread with no error. Only that outcome returns an empty thread.
//
// Gateway access stays open throughout so the admitted turn and its tools can
// finish. Revocation, physical fencing and accounting remain backend steps.
func QuiesceNative(ctx context.Context, control NativeControl, thread string, executionDeadline time.Time,
	bind, ready func(context.Context, string) error) (string, error) {
	output, err := control(ctx, NativeGate)
	if err != nil {
		return "", err
	}
	if _, err = decodeNativeReply(output, NativeGate, NativeStopping); err != nil {
		return "", err
	}
	until := deadline.At(executionDeadline)
	observed, err := observeNativeThread(ctx, control, until.Bound(time.Now(), NativeQuiesceWait), until)
	if err != nil {
		return "", err
	}
	if observed == "" && thread != "" {
		return "", errors.New("native supervisor reports a resumed visit turnless")
	}
	if observed != thread {
		if err = bind(ctx, observed); err != nil {
			return "", err
		}
	}
	thread = observed
	if ready != nil && thread != "" {
		if err = ready(ctx, thread); err != nil {
			return thread, err
		}
	}
	output, err = control(ctx, NativeQuiesce)
	if err != nil {
		return thread, fmt.Errorf("%w: %w", ErrQuiesceUnacknowledged, err)
	}
	if waiting, err := decodeNativeReply(output, NativeQuiesce, NativeStopping); err == nil && waiting.Waiting != "" {
		return thread, &NativeTurnPending{Waiting: waiting.Waiting}
	}
	reply, err := DecodeNativeReply(output, NativeQuiesce, NativeStopped, thread)
	if err == nil && thread == "" && !reply.Turnless {
		return "", errors.New("native quiesce stopped without a bound thread")
	}
	return thread, err
}

// observeNativeThread waits for the native UUID of the conversation the stop
// keeps. It returns an empty UUID when the supervisor reports the visit
// turnless, and ErrNativeTurnPending with what it waits for once wait passes
// before the execution deadline.
func observeNativeThread(ctx context.Context, control NativeControl, wait time.Time, until deadline.Deadline) (string, error) {
	waiting := genericNativeWaiting
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		output, err := control(ctx, NativeStatus)
		if err != nil {
			return "", err
		}
		status, err := DecodeInitialNativeReply(output, NativeStatus, NativeStopping, "")
		if err != nil {
			return "", err
		}
		if status.ThreadID != "" {
			return status.ThreadID, nil
		}
		if status.Turnless {
			return "", nil
		}
		if status.Waiting != "" {
			waiting = status.Waiting
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
			if until.Passed(time.Now()) {
				return "", errors.New("native UUID unavailable before deadline")
			}
			if !time.Now().Before(wait) {
				return "", &NativeTurnPending{Waiting: waiting}
			}
		}
	}
}

// NativeExitCause names why a harness ended without a graceful stop. The
// supervisor decides it once, where the decision is made, and reports it so
// the placement does not have to guess from its own clock.
type NativeExitCause string

const (
	// NativeExitSelf is a harness that exited on its own, before any stop
	// asked it to. Only this cause can make a nonzero code an agent failure.
	NativeExitSelf NativeExitCause = "exited"
	// NativeExitDeadline is a harness the supervisor stopped at the
	// execution deadline.
	NativeExitDeadline NativeExitCause = "deadline"
	// NativeExitTerminated is a harness the supervisor stopped because it
	// was itself told to stop (SIGTERM or SIGINT), as when its container is
	// stopped.
	NativeExitTerminated NativeExitCause = "terminated"
	// NativeExitFailed is a harness the supervisor stopped after a graceful
	// stop failed.
	NativeExitFailed NativeExitCause = "failed"
)

func (c NativeExitCause) valid() bool {
	switch c {
	case NativeExitSelf, NativeExitDeadline, NativeExitTerminated, NativeExitFailed:
		return true
	}
	return false
}

// NativeOpen is what an exit report says of the conversation the person had open
// when Thread alone doesn't name it for certain.
type NativeOpen string

const (
	// NativeOpenNone: the visit is known to have had no conversation.
	NativeOpenNone NativeOpen = "none"
	// NativeOpenUnknown: the supervisor could not find out. Thread is the last
	// one it knew, which the person may have left.
	NativeOpenUnknown NativeOpen = "unknown"
)

// NativeExitReport is what the supervisor writes to its standard output when
// its harness ends without a graceful stop: by itself, at the deadline, or
// stopped by the supervisor. A graceful stop writes none. It is a workload
// observation: a diagnostic for the user, and the thread of a completed turn
// the placement may checkpoint, never a writer fence or accounting fact.
type NativeExitReport struct {
	Code   int             `json:"code"`
	Cause  NativeExitCause `json:"cause"`
	Thread string          `json:"thread,omitempty"`
	// Open qualifies Thread. Without either, whether the visit had a conversation
	// is unknown.
	Open   NativeOpen `json:"open,omitempty"`
	Output string     `json:"output,omitempty"`
}

// NativeExitReportPrefix starts the supervisor's exit report line.
const NativeExitReportPrefix = "sproozi-native-exit "

// NativeExitOutputMax bounds the output tail an exit report carries.
const NativeExitOutputMax = 2048

var terminalControl = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)

// NativeExitOutput turns raw terminal output into at most lines plain lines
// for a person: control sequences and other control characters are removed.
func NativeExitOutput(raw []byte, lines int) string {
	text := terminalControl.ReplaceAllString(string(raw), "")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var kept []string
	for line := range strings.SplitSeq(text, "\n") {
		if i := strings.LastIndexByte(line, '\r'); i >= 0 {
			line = line[i+1:]
		}
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || r == utf8.RuneError {
				return -1
			}
			return r
		}, line))
		if line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) > lines {
		kept = kept[len(kept)-lines:]
	}
	out := strings.Join(kept, "\n")
	if len(out) > NativeExitOutputMax {
		out = out[len(out)-NativeExitOutputMax:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
		// The cut can fall inside a character.
		out = strings.ToValidUTF8(out, "")
	}
	return out
}

// ParseNativeExitReport finds the last exit report in container output and
// bounds what it may claim. Output over the bound is shortened, because the rest
// of the report decides what the stop can save. A report without a known cause, such as one from
// a supervisor older than the cause, is ignored.
func ParseNativeExitReport(logs []byte) (NativeExitReport, bool) {
	var found NativeExitReport
	ok := false
	for line := range bytes.SplitSeq(logs, []byte{'\n'}) {
		rest, isReport := bytes.CutPrefix(bytes.TrimSpace(line), []byte(NativeExitReportPrefix))
		if !isReport {
			continue
		}
		var r NativeExitReport
		if json.Unmarshal(rest, &r) != nil || !r.Cause.valid() ||
			r.Thread != "" && !codexThreadID.MatchString(r.Thread) {
			continue
		}
		r.Output = NativeExitOutput([]byte(r.Output), 20)
		found, ok = r, true
	}
	return found, ok
}
