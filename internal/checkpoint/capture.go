package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"

	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"time"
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
}

// Equal reports the same description of the same bytes.
func (m Metadata) Equal(other Metadata) bool { return reflect.DeepEqual(m, other) }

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
	// Proven is for a task: the capture fails unless that conversation's last turn
	// ended and left no tool call without its result.
	Proven         bool
	IncludeIgnored []string
	// Skip names chat files that an earlier try could not read to the end.
	Skip []string
	// within is the helper's time limit when it is shorter than usual.
	within time.Duration
}

// Capture saves a visit's workspace and every conversation of its agent's home to
// w. The placement must have confirmed that all their writers stopped. It refuses
// the state (ErrStateRefused) only for its workspace, or for a task's conversation.
func Capture(ctx context.Context, w io.Writer, s Selection, maxBytes int64) (Summary, error) {
	c := Contents{Harness: s.Harness, Home: s.Home, Open: Open{ThreadID: s.Thread}, Skip: s.Skip}
	if s.Thread != "" || s.Proven {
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
	files, err := workspace.Prepare(ctx, s.Workspace, workspace.Selection{Ignored: s.IncludeIgnored, Stopped: true}, maxBytes)
	if err != nil {
		return Summary{}, refuseSize(err)
	}
	defer files.Close()
	c.Workspace = files
	summary, err := Write(ctx, w, c, maxBytes)
	if err == nil && s.Proven && summary.ThreadID != s.Thread {
		err = RefuseState(fmt.Errorf("checkpoint: the task's conversation could not be saved: %v", summary.Unopened))
	}
	return summary, refuseSize(err)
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

// maxTries bounds the captures that each leave out one more chat file.
const maxTries = 10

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
// is ErrStateRefused only when capturing again would find the same. It tries once
// more when the helper was killed, and again for as long as another chat file can't
// be read to its end (ExitChatChanged). A visit that an earlier release started
// still has that release's helper, which saves only a conversation that was open and
// has ended.
func (h Helper) Capture(s Selection, maxBytes int64) (Saved, error) {
	data, err := h.capture(s, maxBytes)
	if code, exited := HelperExitCode(err); exited && code == ExitStateRefused {
		err = RefuseState(err)
	}
	if err != nil {
		return Saved{}, err
	}
	saved, err := open(data, maxBytes)
	if err == nil && (saved.Summary.Harness != s.Harness || s.Proven && saved.Summary.Interrupted ||
		saved.Summary.ThreadID != s.Thread && saved.Summary.Unopened == nil) {
		err = errors.New("checkpoint: the helper saved another visit")
	}
	return saved, RefuseState(err)
}

func (h Helper) capture(s Selection, maxBytes int64) ([]byte, error) {
	killed := false
	for range maxTries {
		data, err := h.Run(s.args(CaptureCommand, maxBytes), nil)
		code, exited := HelperExitCode(err)
		switch {
		case err != nil && h.Failed(err):
			if s.Thread == "" {
				return nil, RefuseState(errors.New("checkpoint: the session runs in an earlier release's image, which " +
					"can't save it before its first turn ends"))
			}
			if data, err = h.Run(s.args(legacyCapture, maxBytes), nil); err != nil {
				if h.Failed(err) {
					err = RefuseState(err)
				}
				err = fmt.Errorf("%w: %w", ErrOlderHelper, err)
			}
			return data, err
		case exited && code == exitKilled && killed:
			return nil, RefuseState(fmt.Errorf("checkpoint: the helper was killed twice, as when it runs out of memory: %w", err))
		case exited && code == exitKilled:
			killed = true
		case !exited || code != ExitChatChanged:
			return data, err
		}
	}
	return nil, errors.New("checkpoint: the agent's chat files keep changing")
}

const (
	// CaptureCommand is the helper's command that saves a stopped visit.
	CaptureCommand = "capture"
	// PrepareCommand is its command that restores one for a visit.
	PrepareCommand = "prepare"
	// legacyCapture was that of releases before 0.4.0.
	legacyCapture = "capture-stopped"
)

// SavedBy is s for a helper that ends at d: what it can't check before then must
// not cost the rest.
func (s Selection) SavedBy(d deadline.Deadline) Selection {
	if left, ok := d.Remaining(time.Now()); ok && left > 0 && left < helperTimeout {
		s.within = left
	}
	return s
}

// helperTimeout is how long the helper's operations may take by default.
const helperTimeout = 10 * time.Minute

func (s Selection) args(command string, maxBytes int64) []string {
	args := []string{command, "--harness", string(s.Harness), "--home", s.Home, "--workspace", s.Workspace,
		"--max-bytes", strconv.FormatInt(maxBytes, 10)}
	if s.Thread != "" {
		args = append(args, "--thread", s.Thread)
	}
	if s.Proven && command == CaptureCommand {
		args = append(args, "--proven")
	}
	if s.within > 0 && command == CaptureCommand {
		args = append(args, "--timeout", s.within.Round(time.Second).String())
	}
	for _, name := range s.IncludeIgnored {
		args = append(args, "--include-ignored", name)
	}
	return args
}
