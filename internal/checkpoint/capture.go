package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/strictjson"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// Metadata describes a saved session, never a placement's stop or usage receipt.
type Metadata struct {
	// Harness is empty for a workspace that no agent has worked in yet.
	Harness harness.NativeKind `json:"harness"`
	// ThreadID is the conversation that a resume opens, or empty when it begins a
	// new one.
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	// Interrupted: that turn was stopped before it ended, so it is not a
	// completed one (ADR 0101).
	Interrupted bool   `json:"interrupted,omitempty"`
	SHA256      string `json:"sha256"`
	// Bytes is the size of the stored file, and Unpacked of what it holds.
	Bytes     int                `json:"bytes"`
	Unpacked  int64              `json:"unpacked,omitempty"`
	Workspace workspace.Metadata `json:"workspace"`
	// Unopened is the conversation that was open and can't be opened again, and
	// LeftOut are the chat files that could not be saved.
	Unopened *LeftOutFile `json:"unopened,omitempty"`
	LeftOut  *LeftOut     `json:"leftOut,omitempty"`
	// OnlyOpen: an earlier release's helper saved it, with one chat and no other.
	// That release's Copilot names the chat its visit began in, which after /clear
	// or /new is not the one that was open.
	OnlyOpen bool `json:"onlyOpen,omitempty"`
}

// Equal reports the same description of the same bytes. OnlyOpen is not in them.
func (m Metadata) Equal(other Metadata) bool {
	m.OnlyOpen, other.OnlyOpen = false, false
	return reflect.DeepEqual(m, other)
}

// Acknowledgement is how the helper answers that it restored a saved session.
type Acknowledgement struct {
	Harness  harness.NativeKind `json:"harness"`
	ThreadID string             `json:"threadId"`
	SHA256   string             `json:"sha256"`
}

// Selection is what a capture saves of a stopped visit.
type Selection struct {
	Harness         harness.NativeKind
	Home, Workspace string
	// Thread is the conversation that was open, or empty for none.
	Thread string
	// Newest is for an agent that ended without saying which conversation was open:
	// the one that was written last is opened, and Thread only when there is none.
	Newest bool
	// Proven is for a task: the capture fails unless that conversation's last turn
	// ended and left no tool call without its result.
	Proven         bool
	IncludeIgnored []string
	// Skip names what earlier tries could not read to the end, as Unread does.
	Skip []string
	// Failed are the parts that earlier tries failed in, in that order.
	Failed []Failure
	// Hurried: the time left allows no other try that is as long.
	Hurried bool
	// Packed bounds the saved file, as maxBytes bounds what it holds. Zero leaves it to
	// maxBytes.
	Packed int64
	// Begin, if set, is told which part begins.
	Begin func(Part)
	// until is when the helper ends by itself.
	until deadline.Deadline
}

// Part is a part of a capture whose size an agent decides. When it failed twice, by a
// kill, want of memory or time, or an error of this machine, the next try leaves out the
// least of it that can help, and after two more the rest, so that everything else is
// saved. Nothing else counts, least of all a try that was asked to end.
type Part string

const (
	// PartOpen reads the conversation that was open. Without it a resume begins a new
	// one, and its file is saved as it is.
	PartOpen Part = "open"
	// PartWorkspace reads and writes the workspace: without Git's history first, and then
	// without its files.
	PartWorkspace Part = "workspace"
	// PartChats reads and writes the conversations: without all but the open one first,
	// and then without that one.
	PartChats Part = "chats"
)

// Failure is a part that a try failed in. Slow: its time ran out.
type Failure struct {
	Part Part
	Slow bool
}

// dropped is how much of a part is left out, as a number of steps, and why.
func (s Selection) dropped(p Part) (int, string) {
	failed, why := 0, leftFailed
	for _, f := range s.Failed {
		if f.Part == p {
			failed++
			why = leftFailed
			if f.Slow {
				why = leftSlow
			}
		}
	}
	return failed / 2, why
}

// after is why when p is left out to at least that step, or "".
func (s Selection) after(p Part, step int) string {
	if n, why := s.dropped(p); n >= step {
		return why
	}
	return ""
}

// Unread is what a try could not read to the end, as a name for Selection.Skip, or "".
func Unread(err error) string {
	if chat, ok := errors.AsType[*ChatChanged](err); ok {
		return chatsDir + chat.Path
	}
	if file, ok := errors.AsType[*workspace.Changed](err); ok {
		return workspaceDir + file.Path
	}
	return ""
}

// skip are the names in s.Skip below dir, without it.
func (s Selection) skip(dir string) []string {
	var names []string
	for _, name := range s.Skip {
		if below, ok := strings.CutPrefix(name, dir); ok {
			names = append(names, below)
		}
	}
	return names
}

func (s Selection) begin(p Part) {
	if s.Begin != nil {
		s.Begin(p)
	}
}

// Capture saves a visit's workspace and every conversation of its agent's home to
// w. The placement must have confirmed that all their writers stopped. It refuses
// the state (ErrStateRefused) only for its workspace, or for a task's conversation.
func Capture(ctx context.Context, w io.Writer, s Selection, maxBytes int64) (Summary, error) {
	// The agent's commands can have closed a directory to their own user, who owns it.
	look, cancel := workspace.Share(ctx, 8)
	_, closeHome := workspace.OpenDirectories(look, s.Home, false)
	cancel()
	defer closeHome()
	c := Contents{Harness: s.Harness, Home: s.Home, Open: Open{ThreadID: s.Thread}, Skip: s.skip(chatsDir),
		OnlyOpen: s.after(PartChats, 1), WithoutAll: s.after(PartChats, 2), begin: s.begin}
	if s.Newest && !s.Proven {
		thread, err := s.newest(ctx)
		if err != nil {
			return Summary{}, err
		}
		s.Thread = cmp.Or(thread, s.Thread)
		c.Open.ThreadID = s.Thread
	}
	switch {
	case s.Thread == "" && !s.Proven:
	case s.after(PartOpen, 1) != "" && !s.Proven:
		c.unreadable = true
	default:
		s.begin(PartOpen)
		open, err := s.open(maxBytes)
		if err != nil && s.Proven {
			return Summary{}, RefuseState(err)
		}
		if err != nil {
			c.unreadable = true
		} else {
			c.Open = open
		}
	}
	if s.Packed <= 0 {
		files, err := s.prepare(ctx, c, maxBytes)
		if err != nil {
			return Summary{}, refuseSize(err)
		}
		defer files.Close()
		c.Workspace = files
		summary, err := s.write(ctx, w, c, maxBytes)
		return summary, refuseSize(err)
	}
	// The saved file's size is only known once it is written: passes that count it find
	// the room for which the plan leaves out enough, as it would for less room.
	var last Summary
	defer func() { c.Workspace.Close() }()
	room, size, err := fitPacked(maxBytes, s.Packed, func(room int64) (int64, int64, error) {
		c.Workspace.Close()
		// What less room leaves out is the file bound's, in the workspace as in the chats.
		c.packed, c.volume = room < maxBytes, maxBytes
		files, err := s.prepare(ctx, c, room)
		c.Workspace = files
		if err != nil {
			return 0, 0, err
		}
		counted := &boundedWriter{left: math.MaxInt64}
		last, err = s.write(ctx, counted, c, room)
		return last.Room, counted.written, err
	})
	if err != nil {
		return last, refuseSize(err)
	}
	// What was counted, written again, is the same bytes: a file that is not stops before
	// it passes the bound, and is a try that failed.
	out := &boundedWriter{to: w, left: s.Packed}
	summary, err := s.write(ctx, out, c, room)
	if err == nil && out.written != size {
		err = fmt.Errorf("checkpoint: the saved file took %d bytes, and %d when it was counted", out.written, size)
	}
	return summary, refuseSize(err)
}

// fitPacked finds the most room, up to room, for which pass writes a file of at most
// packed bytes, and that size. pass reports the room that what it wrote takes, the
// size of the file, and workspace.ErrByteLimit for room that the workspace alone
// passes. Less room leaves out more, in the plan's order; the plan can keep Git's
// history for less room, so the room is found by halving, from an estimate.
func fitPacked(room, packed int64, pass func(room int64) (used, size int64, err error)) (int64, int64, error) {
	// The workspace alone needs more than low, and high makes too large a file.
	low, high := int64(0), room+1
	for try, first := room, true; first || high-low > minFitStep; first = false {
		used, size, err := pass(try)
		switch {
		case errors.Is(err, workspace.ErrByteLimit) && try < room:
			low = try
		case err != nil:
			return 0, 0, err
		case size <= packed:
			return try, size, nil
		default:
			high = try
			// As much less room as the file is over, and a little more, so that the plan
			// leaves out at least one more thing.
			try = min(used-used/16, int64(float64(used)*float64(packed)/float64(size)))
		}
		if try <= low || try >= high {
			try = low + (high-low)/2
		}
	}
	return 0, 0, RefuseState(fmt.Errorf("%w: even the least that a save keeps takes more than the %s its file may "+
		"hold (maxCheckpointBytes)", ErrPackedTooLarge, mebibytes(packed)))
}

// minFitStep is the least room that fitPacked tells apart.
const minFitStep = 64 << 10

// prepare reads the workspace for a save of room.
func (s Selection) prepare(ctx context.Context, c Contents, room int64) (*workspace.Snapshot, error) {
	s.begin(PartWorkspace)
	open, others := c.chatBytes(ctx)
	return workspace.Prepare(ctx, s.Workspace, workspace.Selection{Ignored: s.IncludeIgnored, Stopped: true,
		Keep: open, Spare: others, Packed: c.packed,
		WithoutHistory: s.after(PartWorkspace, 1), WithoutFiles: s.after(PartWorkspace, 2),
		Again: slices.Contains(s.Failed, Failure{Part: PartWorkspace, Slow: true}), Hurried: s.Hurried, Skip: s.skip(workspaceDir)}, room)
}

// write writes c, whose workspace was prepared for room, to w.
func (s Selection) write(ctx context.Context, w io.Writer, c Contents, room int64) (Summary, error) {
	s.begin(PartChats)
	summary, err := Write(ctx, w, c, room)
	if err == nil && s.Proven && summary.ThreadID != s.Thread {
		err = RefuseState(fmt.Errorf("checkpoint: the task's conversation could not be saved: %v", summary.Unopened))
	}
	return summary, err
}

// ErrPackedTooLarge is a save whose file would pass its bound, maxCheckpointBytes.
var ErrPackedTooLarge = fmt.Errorf("checkpoint: the saved file is larger than its limit: %w", harness.ErrStateTooLarge)

// boundedWriter counts what it writes to to, if any, and fails before it writes more than left.
type boundedWriter struct {
	to      io.Writer
	left    int64
	written int64
}

func (b *boundedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > b.left {
		return 0, fmt.Errorf("%w: it passes its bound", ErrPackedTooLarge)
	}
	n := len(data)
	var err error
	if b.to != nil {
		n, err = b.to.Write(data)
	}
	b.left -= int64(n)
	b.written += int64(n)
	return n, err
}

// mebibytes is n as a number of MiB.
func mebibytes(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// newest is the person's conversation that was written last, or "". One that can't be
// read counts: the capture then names it.
func (s Selection) newest(ctx context.Context) (string, error) {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return "", err
	}
	home, end, _ := openHome(s.Home)
	defer end()
	look, cancel := workspace.Share(ctx, 4)
	defer cancel()
	files, err := listChats(look, home, Contents{}, h.Chats, maxChatEntries, &LeftOut{})
	if err != nil {
		return "", err
	}
	slices.SortStableFunc(files, func(a, b chatFile) int { return b.written.Compare(a.written) })
	for _, f := range files {
		if f.chat == "" || !f.row() {
			continue
		}
		if h.Chats.Others != nil {
			f.open = func() (io.ReadCloser, error) { return home.Open(f.path) }
			if look.Err() == nil && h.Chats.Others(firstRow(f)) {
				continue
			}
		}
		return f.chat, nil
	}
	return "", nil
}

// open reads the conversation that was open.
func (s Selection) open(maxBytes int64) (Open, error) {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return Open{}, err
	}
	unended := harness.AnyTurn
	if s.Proven {
		unended = ""
	}
	state, err := h.CaptureState(s.Home, s.Workspace, s.Thread, unended, maxBytes)
	if err != nil {
		return Open{}, err
	}
	if s.Proven {
		if err = state.ValidateContinuity(maxBytes); err != nil {
			return Open{}, err
		}
	}
	open, err := openOf(state)
	if !s.Proven {
		open.FinalText, open.FinalTextCut = "", false
	}
	return open, err
}

// refuseSize refuses a workspace that exceeds the bound. Nothing writes any more,
// so a retry would find the same.
func refuseSize(err error) error {
	if errors.Is(err, workspace.ErrByteLimit) {
		return RefuseState(err)
	}
	return err
}

// CaptureLocal saves a person's own Git workspace, which a first visit starts from.
// Nothing in it may be left out. As for any save, what it holds is bounded by room,
// and its file by packed (ErrPackedTooLarge).
func CaptureLocal(ctx context.Context, root string, selectedIgnored []string, room, packed int64) ([]byte, error) {
	files, err := workspace.PrepareLocal(ctx, root, selectedIgnored, room)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	var out bytes.Buffer
	if _, err = Write(ctx, &boundedWriter{to: &out, left: packed}, Contents{Workspace: files}, room); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// OfWorkspace is the saved session of a workspace that no agent has worked in yet.
func OfWorkspace(ctx context.Context, files *workspace.Snapshot, maxBytes int64) ([]byte, error) {
	var out bytes.Buffer
	_, err := Write(ctx, &out, Contents{Workspace: files}, maxBytes)
	return out.Bytes(), err
}

// Inspect checks all of a saved session except for Git's objects, which a restore
// checks, and reports its exact digest.
func Inspect(data []byte, maxBytes int64) (Metadata, error) {
	s, err := open(data, maxBytes)
	return s.Metadata, err
}

// Saved is a saved session that was read and checked as Inspect does.
type Saved struct {
	Data    []byte
	Summary Summary
	Metadata
}

func open(data []byte, maxBytes int64) (Saved, error) {
	r, err := NewReader(bytes.NewReader(data), maxBytes)
	if err != nil {
		return Saved{}, err
	}
	defer r.Close()
	if err = r.Check(); err != nil {
		return Saved{}, err
	}
	return Saved{Data: data, Summary: r.Summary, Metadata: r.Metadata()}, nil
}

// Describe reads only the summary of a saved session.
func Describe(data []byte, maxBytes int64) (Summary, error) {
	r, err := NewReader(bytes.NewReader(data), maxBytes)
	if err != nil {
		return Summary{}, err
	}
	defer r.Close()
	return r.Summary, nil
}

// The fixed places of a visit's work on its volume.
const volumeRoot = "/workspace/session/"

// OfVisit selects all of a stopped visit on its volume. A task's is proven.
func OfVisit(kind harness.NativeKind, thread, task string, includeIgnored []string) (Selection, error) {
	directory, err := harness.NativeDirectory(kind)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Harness: kind, Home: volumeRoot + directory, Workspace: volumeRoot + "workspace", Thread: thread,
		Proven: task != "", IncludeIgnored: includeIgnored}, nil
}

// CheckWorkspace lists what a save of a visit's workspace would leave out now, while its
// agent still runs.
func CheckWorkspace(ctx context.Context, s Selection, maxBytes int64) (workspace.Omissions, error) {
	files, err := workspace.Prepare(ctx, s.Workspace, workspace.Selection{Ignored: s.IncludeIgnored, Stopped: true, Beforehand: true}, maxBytes)
	if err != nil {
		return workspace.Omissions{}, err
	}
	defer files.Close()
	return files.Omitted(), nil
}

// LeavesOut asks the helper for CheckWorkspace's answer: nil when nothing is left out.
// An earlier release's helper doesn't know the command, and saves only the open chat.
func (h Helper) LeavesOut(s Selection, maxBytes int64) (*workspace.Omissions, error) {
	s.Thread, s.Proven, s.Newest = "", false, false
	if older, err := h.older(); err != nil || older {
		// Its helper saves only the open chat. The stop says so when it ends, and holds
		// nothing for it: a refusal on every stop would only teach --anyway.
		return nil, err
	}
	data, err := h.Run(append(s.args(CheckCommand, maxBytes), "--timeout", checkTimeout.String()), nil)
	if err != nil {
		return nil, err
	}
	var o workspace.Omissions
	if err = strictjson.Decode(data, 4, &o); err != nil || o.Count == 0 {
		return nil, err
	}
	if !o.Valid() {
		return nil, errors.New("checkpoint: invalid list of what a save would leave out")
	}
	return &o, nil
}

// checkTimeout keeps a stop from waiting long for the check, which it can do without.
const checkTimeout = 10 * time.Second

// maxFailed is how often a capture whose Part failed is repeated: each of the five steps
// leaves out more after two of them.
const maxFailed = 10

// maxTries bounds also those that each leave out files that can't be read to their end.
const maxTries = 2 * maxFailed

// StopBudget is all the time that a stop's save may take, its tries together, on every
// placement. Each try has less of what is left, and one with less than CaptureTimeout
// leaves out at once what runs out of time, saying that time was the reason.
const StopBudget = 10 * time.Minute

// progressKey carries a stop's Progress in its context.
type progressKey struct{}

// WithProgress has a stop under ctx tell report what its save is doing.
func WithProgress(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, progressKey{}, report)
}

// ProgressOf is the report that WithProgress set, or one that tells nobody.
func ProgressOf(ctx context.Context) func(string) {
	if report, ok := ctx.Value(progressKey{}).(func(string)); ok {
		return report
	}
	return func(string) {}
}

// Helper is how a placement runs the checkpoint helper.
type Helper struct {
	// Progress, if set, is told what the save is doing while it tries again.
	Progress func(string)
	// Run runs the helper with these arguments and input, and returns what it wrote.
	Run func(args []string, input []byte) ([]byte, error)
	// Failed reports a command that the helper itself ended with 1, as one that an
	// older helper doesn't know.
	Failed func(error) bool
}

// ErrOlderHelper reports an image of an earlier release, whose helper can't read a
// saved session of this one.
var ErrOlderHelper = errors.New("checkpoint: the image is from an earlier release")

// Prepare has the helper restore a saved session for a visit that opens thread, if
// any. A repeated one restores nothing again.
func (h Helper) Prepare(kind harness.NativeKind, thread, digest string, data []byte, maxBytes int64) error {
	if older, err := h.older(); err != nil || older {
		if older {
			err = ErrOlderHelper
		}
		return err
	}
	output, err := h.Run([]string{PrepareCommand, harnessFlag, string(kind),
		"--max-bytes", strconv.FormatInt(maxBytes, 10), "--sha256", digest}, data)
	if err != nil {
		return err
	}
	var restored Acknowledgement
	if err = json.Unmarshal(output, &restored); err != nil ||
		restored != (Acknowledgement{Harness: kind, ThreadID: thread, SHA256: digest}) {
		return errors.New("checkpoint: the helper restored another saved session")
	}
	return nil
}

// Capture has the helper save s of a fenced visit, and checks what it wrote. An error
// is ErrStateRefused only when capturing again would find the same. It tries again
// when the helper was killed or asks for it (ExitTryAgain), as the helper then
// leaves out what keeps failing. A visit that an earlier release started
// still has that release's helper, which saves only a conversation that was open and
// has ended.
func (h Helper) Capture(s Selection, maxBytes int64) (Saved, error) {
	data, older, err := h.capture(s, maxBytes)
	if code, exited := HelperExitCode(err); exited && code == ExitStateRefused {
		err = RefuseState(err)
	}
	if err != nil {
		return Saved{}, err
	}
	saved, err := open(data, maxBytes)
	saved.OnlyOpen = saved.OnlyOpen || older
	if err == nil && (saved.Summary.Harness != s.Harness || s.Proven && saved.Summary.Interrupted ||
		saved.Summary.ThreadID != s.Thread && saved.Summary.Unopened == nil && !s.Newest) {
		err = errors.New("checkpoint: the helper saved another visit")
	}
	if s.Proven {
		return saved, RefuseState(err)
	}
	// What can't be read says nothing about the visit, which is still there.
	return saved, err
}

func (h Helper) capture(s Selection, maxBytes int64) (data []byte, older bool, err error) {
	if end := time.Now().Add(StopBudget); !s.until.Set() || s.until.Time().After(end) {
		s.until = deadline.At(end)
	}
	// From the first question on, so that a person never sees a running save as a wait.
	progress := func(try int) {
		if h.Progress == nil {
			return
		}
		left, _ := s.until.Remaining(time.Now())
		what := "the first try"
		if try > 1 {
			what = fmt.Sprintf("try %d, as the one before failed", try)
		}
		h.Progress(fmt.Sprintf(Saving+": %s; at most %s more before it saves what it can", what, left.Round(time.Second)))
	}
	progress(1)
	// Which release the helper is comes from its own answer, never from how a try ended.
	if older, err = h.older(); err != nil || older {
		if err == nil {
			data, err = h.legacy(s, maxBytes)
		}
		return data, older, err
	}
	killed, late := 0, 0
	for try := 1; try <= maxTries; try++ {
		if try > 1 {
			progress(try)
		}
		data, err = h.Run(s.args(CaptureCommand, maxBytes), nil)
		code, exited := HelperExitCode(err)
		switch {
		case exited && code == exitKilled && killed == maxFailed:
			return nil, false, RefuseState(fmt.Errorf("checkpoint: the helper was killed every time, as when it runs out of memory: %w", err))
		case exited && code == exitKilled:
			killed++
		case errors.Is(err, ErrCallCutShort):
			// The next try takes over from the one that hangs.
		case !exited || code != ExitTryAgain:
			return data, false, err
		}
		// Once the time is spent, each hurried try leaves out one more step of what
		// fails; past the last step, more tries save no more. Stopping again goes on
		// with the notes.
		if left, _ := s.until.Remaining(time.Now()); left < time.Second {
			if late++; late == lateTries {
				return nil, false, fmt.Errorf("checkpoint: the save's time ran out before what the agent left could be "+
					"saved; stopping again goes on from where it ended: %w", err)
			}
		}
	}
	return nil, false, errors.New("checkpoint: the helper still fails at what the agent left")
}

// older asks the helper which format it saves, before anything else. An earlier
// release's helper answers that it doesn't know the command; any other failure says
// nothing of the release and is the stop's, to be repeated.
func (h Helper) older() (bool, error) {
	data, err := h.Run([]string{VersionCommand}, nil)
	if err != nil {
		// Only a helper before 0.4.0 fails the question itself: it refuses every
		// command it doesn't know. Anything else, such as a call cut short, says
		// nothing about the release.
		if h.Failed(err) {
			return true, nil
		}
		return false, fmt.Errorf("checkpoint: the helper did not say which release it is: %w", err)
	}
	if format, err := strconv.Atoi(strings.TrimSpace(string(data))); err != nil || format < FormatVersion {
		return false, fmt.Errorf("checkpoint: the helper names no format this release saves: %q", data)
	}
	return false, nil
}

// legacy has an earlier release's helper save what it can: only a conversation that
// was open.
func (h Helper) legacy(s Selection, maxBytes int64) ([]byte, error) {
	if s.Thread == "" {
		return nil, RefuseState(errors.New("checkpoint: the session runs in an earlier release's image, which " +
			"can't save it before its first turn ends, or after /clear in Claude Code"))
	}
	// Its limit is that of the file it writes.
	if s.Packed > 0 {
		maxBytes = s.Packed
	}
	data, err := h.Run(s.args(legacyCapture, maxBytes), nil)
	if err != nil {
		if h.Failed(err) {
			err = RefuseState(err)
		}
		err = fmt.Errorf("%w: %w", ErrOlderHelper, err)
	}
	return data, err
}

// Adopt tells a helper that replaced one which ended which restore the volume holds,
// so that it may save it: the placement saw the first helper acknowledge it.
func (h Helper) Adopt(kind harness.NativeKind, thread, digest string) error {
	// As for every command, only the helper's own answer makes it an earlier one.
	if older, err := h.older(); err != nil || older {
		if older {
			err = ErrOlderHelper
		}
		return err
	}
	args := []string{AdoptCommand, harnessFlag, string(kind), "--sha256", digest}
	if thread != "" {
		args = append(args, "--thread", thread)
	}
	_, err := h.Run(args, nil)
	if code, exited := HelperExitCode(err); exited && code == ExitNothingToTakeOver {
		return fmt.Errorf("%w: %w", ErrNothingToTakeOver, err)
	}
	return err
}

// ErrNothingToTakeOver is a helper that replaced one which ended and found the volume
// empty: its work ended with the containers, as a Docker volume in memory does.
var ErrNothingToTakeOver = errors.New("checkpoint: the volume holds no work to save")

// KeepCommand runs a container that only holds the visit's volume (cmd/checkpoint).
const KeepCommand = "keep"

// harnessFlag names the agent of a helper command.
const harnessFlag = "--harness"

// CallLimit is how long a placement lets one run of the helper with args take before
// it ends it, so that output nobody reads never holds a stop past its budget: a try's
// own time and the grace in which the helper ends itself, or for a command with no
// time of its own, the whole budget. A restore has none.
func CallLimit(args []string) time.Duration {
	if i := slices.Index(args, "--timeout"); i >= 0 && i+1 < len(args) {
		if limit, err := time.ParseDuration(args[i+1]); err == nil {
			return limit + HelperGrace
		}
	}
	switch {
	case len(args) == 0:
		return StopBudget
	case args[0] == PrepareCommand:
		return 0
	case args[0] == VersionCommand, args[0] == AdoptCommand:
		return HelperGrace
	}
	// An earlier release's capture has no time of its own: with the question asked
	// before it, it stays inside the stop's budget.
	return StopBudget - HelperGrace
}

// CallContext bounds ctx by CallLimit(args), for one run of the helper.
func CallContext(ctx context.Context, args []string) (context.Context, context.CancelFunc) {
	if limit := CallLimit(args); limit > 0 {
		return context.WithTimeout(ctx, limit)
	}
	return context.WithCancel(ctx)
}

// ErrCallCutShort is a run of the helper that its placement ended at CallLimit, as
// when output nobody reads holds it. It says nothing of the work: a try ended so is
// a failed try, and the next one goes on while the stop has time.
var ErrCallCutShort = errors.New("checkpoint: the helper's call ran past its time and was ended")

// BoundCall runs the helper once through run, bounded by CallContext, and marks a run
// that the bound ended with ErrCallCutShort.
func BoundCall(ctx context.Context, args []string, run func(context.Context) ([]byte, error)) ([]byte, error) {
	call, cancel := CallContext(ctx, args)
	defer cancel()
	data, err := run(call)
	if err != nil && ctx.Err() == nil && errors.Is(call.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", ErrCallCutShort, err)
	}
	return data, err
}

// HelperGrace is how long after its own time a helper's command ends by itself,
// whatever it hangs in, and how much more a placement waits for that.
const HelperGrace = 30 * time.Second

// AdoptCommand has a helper take over the restore of one that ended (Helper.Adopt).
const AdoptCommand = "adopt"

const (
	// CaptureCommand is the helper's command that saves a stopped visit.
	CaptureCommand = "capture"
	// PrepareCommand is its command that restores one for a visit.
	PrepareCommand = "prepare"
	// CheckCommand is its command that lists what a save would leave out.
	CheckCommand = "check"
	// VersionCommand is its command that names the format it saves.
	VersionCommand = "version"
	// legacyCapture was that of releases before 0.4.0.
	legacyCapture = "capture-stopped"
)

// SavedBy is s for a helper that ends at d: what it can't check before then must
// not cost the rest.
func (s Selection) SavedBy(d deadline.Deadline) Selection {
	s.until = d
	return s
}

// Saving starts the progress a stop reports while its save tries again.
const Saving = "its work to be saved"

// lateTries is how many tries may fail once a stop's time is spent: one for each step
// down (the workspace without history, then without files; the chats but the open one,
// then none; the open chat as a new one) and one more.
const lateTries = 6

// CaptureTimeout is how long one try may take. It is less than an executor gives a
// stop to settle, so that a stop outlives a try that fails.
const CaptureTimeout = 4 * time.Minute

// timeout is how long the next try may take. Before a deadline it leaves time for
// another one, which then leaves out what this one failed at.
func (s Selection) timeout() time.Duration {
	left, ok := s.until.Remaining(time.Now())
	if !ok {
		return CaptureTimeout
	}
	return max(time.Second, min(CaptureTimeout, left*3/5)).Round(time.Second)
}

// hurried: the next try is shorter than one that nobody hurries.
func (s Selection) hurried() bool { return s.timeout() < CaptureTimeout }

func (s Selection) args(command string, maxBytes int64) []string {
	args := []string{command, harnessFlag, string(s.Harness), "--home", s.Home, "--workspace", s.Workspace,
		"--max-bytes", strconv.FormatInt(maxBytes, 10)}
	if s.Thread != "" {
		args = append(args, "--thread", s.Thread)
	}
	if s.Proven && command == CaptureCommand {
		args = append(args, "--proven")
	}
	if s.Newest && command == CaptureCommand {
		args = append(args, "--newest")
	}
	if s.Packed > 0 && command == CaptureCommand {
		args = append(args, "--max-packed", strconv.FormatInt(s.Packed, 10))
	}
	if command == CaptureCommand {
		args = append(args, "--timeout", s.timeout().String())
		if s.hurried() {
			args = append(args, "--hurried")
		}
	}
	for _, name := range s.IncludeIgnored {
		args = append(args, "--include-ignored", name)
	}
	return args
}
