package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strconv"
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
	// OnlyOpen: the visit ran in an earlier release's image, whose helper saved no
	// chat but the open one.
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
	// Skip names chat files that an earlier try could not read to the end.
	Skip []string
	// Without are the parts that an earlier try did not live through.
	Without []Part
	// Begin, if set, is told which part begins.
	Begin func(Part)
	// until is when the helper ends by itself.
	until deadline.Deadline
}

// Part is a part of a capture whose size an agent decides. A try that hangs, runs out
// of time or memory, or is ended in one is repeated without it, so that the rest is
// saved.
type Part string

const (
	// PartOpen reads the conversation that was open. Without it a resume begins a new
	// one, and its file is saved as it is.
	PartOpen Part = "open"
	// PartWorkspace is the workspace. It is repeated without Git's history, and then
	// without its files.
	PartWorkspace Part = "workspace"
	// PartChats are the other conversations.
	PartChats Part = "chats"
	// PartWriting writes what was chosen. It is repeated without the two before it.
	PartWriting Part = "writing"
)

func (s Selection) without(p Part) bool {
	return slices.Contains(s.Without, p) || (p == PartWorkspace || p == PartChats) && slices.Contains(s.Without, PartWriting)
}

// twice reports that a part failed also without what its first repeat left out.
func (s Selection) twice(p Part) bool {
	first := slices.Index(s.Without, p)
	return first >= 0 && slices.Contains(s.Without[first+1:], p)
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
	c := Contents{Harness: s.Harness, Home: s.Home, Open: Open{ThreadID: s.Thread}, Skip: s.Skip,
		OnlyOpen: s.without(PartChats), chosen: func() { s.begin(PartWriting) }}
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
	case s.without(PartOpen) && !s.Proven:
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
	s.begin(PartWorkspace)
	files, err := workspace.Prepare(ctx, s.Workspace, workspace.Selection{Ignored: s.IncludeIgnored, Stopped: true,
		WithoutHistory: s.without(PartWorkspace), WithoutFiles: s.twice(PartWorkspace)}, maxBytes)
	if err != nil {
		return Summary{}, refuseSize(err)
	}
	defer files.Close()
	c.Workspace = files
	s.begin(PartChats)
	summary, err := Write(ctx, w, c, maxBytes)
	if err == nil && s.Proven && summary.ThreadID != s.Thread {
		err = RefuseState(fmt.Errorf("checkpoint: the task's conversation could not be saved: %v", summary.Unopened))
	}
	return summary, refuseSize(err)
}

// newest is the person's conversation that was written last, or "". One that can't be
// read counts: the capture then names it.
func (s Selection) newest(ctx context.Context) (string, error) {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return "", err
	}
	home, err := os.OpenRoot(s.Home)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = home.Close() }()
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
// Nothing in it may be left out.
func CaptureLocal(ctx context.Context, root string, selectedIgnored []string, maxBytes int64) ([]byte, error) {
	files, err := workspace.PrepareLocal(ctx, root, selectedIgnored, maxBytes)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	return OfWorkspace(ctx, files, maxBytes)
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
	data, err := h.Run(append(s.args(CheckCommand, maxBytes), "--timeout", checkTimeout.String()), nil)
	if err != nil && h.Failed(err) && strings.Contains(err.Error(), legacyUnknown) {
		return &workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: "other chats", Reason: reasonLegacyChats}}}, nil
	}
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

// maxTries bounds the captures that each leave out one more chat file.
const maxTries = 10

// maxKilled is how often a killed helper is run again: each time without one more Part.
const maxKilled = 5

// Helper is how a placement runs the checkpoint helper.
type Helper struct {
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
	output, err := h.Run([]string{PrepareCommand, "--harness", string(kind),
		"--max-bytes", strconv.FormatInt(maxBytes, 10), "--sha256", digest}, data)
	if err != nil {
		if h.Failed(err) {
			return fmt.Errorf("%w: %w", ErrOlderHelper, err)
		}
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
// when the helper was killed or asks for it (ExitChatChanged), as the helper then
// leaves out what it failed at. A visit that an earlier release started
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
	saved.OnlyOpen = older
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
	killed := 0
	for range maxTries {
		data, err = h.Run(s.args(CaptureCommand, maxBytes), nil)
		code, exited := HelperExitCode(err)
		switch {
		case err != nil && h.Failed(err):
			if s.Thread == "" {
				return nil, false, RefuseState(errors.New("checkpoint: the session runs in an earlier release's image, which " +
					"can't save it before its first turn ends, or after /clear in Claude Code"))
			}
			if data, err = h.Run(s.args(legacyCapture, maxBytes), nil); err != nil {
				if h.Failed(err) {
					err = RefuseState(err)
				}
				err = fmt.Errorf("%w: %w", ErrOlderHelper, err)
			}
			return data, true, err
		case exited && code == exitKilled && killed == maxKilled:
			return nil, false, RefuseState(fmt.Errorf("checkpoint: the helper was killed every time, as when it runs out of memory: %w", err))
		case exited && code == exitKilled:
			killed++
		case !exited || code != ExitChatChanged:
			return data, false, err
		}
	}
	return nil, false, errors.New("checkpoint: the helper still fails at what the agent left")
}

const (
	// CaptureCommand is the helper's command that saves a stopped visit.
	CaptureCommand = "capture"
	// PrepareCommand is its command that restores one for a visit.
	PrepareCommand = "prepare"
	// CheckCommand is its command that lists what a save would leave out.
	CheckCommand = "check"
	// legacyCapture was that of releases before 0.4.0.
	legacyCapture = "capture-stopped"
	// legacyUnknown is how their helper refuses a command that it doesn't know.
	legacyUnknown = "unsupported checkpoint operation"
	// reasonLegacyChats is what their helper leaves out.
	reasonLegacyChats = "not saved if there are any, as the session runs in an earlier release's agent image, which saves only the open chat"
)

// SavedBy is s for a helper that ends at d: what it can't check before then must
// not cost the rest.
func (s Selection) SavedBy(d deadline.Deadline) Selection {
	s.until = d
	return s
}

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

func (s Selection) args(command string, maxBytes int64) []string {
	args := []string{command, "--harness", string(s.Harness), "--home", s.Home, "--workspace", s.Workspace,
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
	if command == CaptureCommand {
		args = append(args, "--timeout", s.timeout().String())
	}
	for _, name := range s.IncludeIgnored {
		args = append(args, "--include-ignored", name)
	}
	return args
}
