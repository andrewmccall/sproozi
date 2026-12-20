package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// Fit is whether a visit's work could be saved as it is, before a stop ends
// the harness (ADR 0083). The zero Fit is not known.
type Fit string

const (
	// FitSaves: a capture would save it.
	FitSaves Fit = "saves"
	// FitOverLimit: it is larger than the limit set, and a higher limit that a
	// person can set would save it.
	FitOverLimit Fit = "over_limit"
	// FitTooLarge: no limit a person can set would save it.
	FitTooLarge Fit = "too_large"
	// FitNoRoom: the capture would have no room for its copy of Git's objects.
	FitNoRoom Fit = "no_room"
	// FitDamaged: the conversation does not validate.
	FitDamaged Fit = "damaged"
)

// ParseFit reads a Fit from the check's reply.
func ParseFit(data []byte) (Fit, error) {
	var fit Fit
	if err := json.Unmarshal(data, &fit); err != nil {
		return "", err
	}
	switch fit {
	case FitSaves, FitOverLimit, FitTooLarge, FitNoRoom, FitDamaged:
		return fit, nil
	}
	return "", errors.New("checkpoint: unknown check result")
}

// Selection is what a capture saves: one conversation and one workspace.
type Selection struct {
	Harness                 harness.NativeKind
	Home, Workspace, Thread string
	// Unended is the turn whose missing end the stop's capture accepts.
	Unended           harness.UnendedTurn
	IncludeIgnored    []string
	InstructionDigest string
	// Scratch is where the capture may copy Git's objects (ScratchFor). Only the
	// first is out of the harness's reach, so the check copies to no other.
	Scratch []string
}

// Check captures the selection as a stop would, with the limit a stop would
// apply, and keeps only what came of it. What that limit refuses it measures
// against most, the highest limit a person can set. Writers may still run, so
// the result is a forecast: the stop's own capture decides. An error means that
// the check itself failed.
func Check(ctx context.Context, s Selection, limit, most int64) (Fit, error) {
	err := s.try(ctx, limit)
	if tooLarge(err) && limit < most {
		if err = s.measure(ctx, most); err == nil {
			return FitOverLimit, nil
		}
	}
	switch {
	case err == nil:
		return FitSaves, nil
	case errors.Is(err, workspace.ErrNoRoom):
		if s.tooLargeWithoutGit(ctx, most) {
			return FitTooLarge, nil
		}
		return FitNoRoom, nil
	case !errors.Is(err, ErrStateRefused):
		return "", err
	case tooLarge(err):
		return FitTooLarge, nil
	}
	return FitDamaged, nil
}

// encodedSize is about how large an artifact is that holds n bytes, in base64,
// besides what it says of them, such as their names.
func encodedSize(n int64) int64 { return (n+2)/3*4 + 64<<10 }

func tooLarge(err error) bool {
	return errors.Is(err, harness.ErrStateTooLarge) || errors.Is(err, workspace.ErrByteLimit)
}

// measure refuses a selection whose artifact would be larger than limit. It
// makes no artifact, so it needs about half the memory of a capture.
func (s Selection) measure(ctx context.Context, limit int64) error {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return err
	}
	state, err := h.CaptureState(s.Home, s.Workspace, s.Thread, s.Unended, limit)
	if err != nil {
		return err
	}
	size := int64(state.Size())
	copies, err := s.copies(limit - size)
	if err != nil {
		return err
	}
	if !copies {
		return s.estimate(ctx, size, limit)
	}
	files, err := workspace.CaptureStopped(ctx, s.Workspace, s.IncludeIgnored, limit-size, s.Scratch...)
	if errors.Is(err, workspace.ErrByteLimit) {
		return RefuseState(err)
	}
	if err != nil {
		return err
	}
	if encodedSize(size+int64(len(files))) > limit {
		return RefuseState(errArtifactTooLarge)
	}
	return nil
}

// copies says whether the check copies Git's objects, as the capture will, or
// has to estimate, because the capture will use a place where a harness that
// still runs could change the copy.
func (s Selection) copies(limit int64) (bool, error) {
	if len(s.Scratch) == 0 {
		return true, nil
	}
	dir, err := workspace.ScratchFor(s.Workspace, limit, s.Scratch)
	if errors.Is(err, workspace.ErrByteLimit) {
		err = RefuseState(err)
	}
	return dir == s.Scratch[0], err
}

// estimate stands in for a check that doesn't copy Git's objects. It may call
// work too large that fits, never the reverse, because it counts objects that a
// capture leaves out (workspace.MeasureStopped).
func (s Selection) estimate(ctx context.Context, state, limit int64) error {
	objects, files, err := workspace.MeasureStopped(ctx, s.Workspace, s.IncludeIgnored, limit)
	if errors.Is(err, workspace.ErrByteLimit) || err == nil && encodedSize(state+objects+files) > limit {
		return RefuseState(errArtifactTooLarge)
	}
	return err
}

// tooLargeWithoutGit reports that the conversation and the working files alone
// are over limit, so making room for Git's objects would save nothing. Those
// objects don't count, as some of them may be left out.
func (s Selection) tooLargeWithoutGit(ctx context.Context, limit int64) bool {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return false
	}
	state, err := h.CaptureState(s.Home, s.Workspace, s.Thread, s.Unended, limit)
	if err != nil {
		return tooLarge(err)
	}
	_, files, err := workspace.MeasureStopped(ctx, s.Workspace, s.IncludeIgnored, limit)
	return errors.Is(err, workspace.ErrByteLimit) || err == nil && encodedSize(int64(state.Size())+files) > limit
}

func (s Selection) try(ctx context.Context, limit int64) error {
	if copies, err := s.copies(limit); err != nil || !copies {
		if err != nil {
			return err
		}
		return s.measure(ctx, limit)
	}
	data, _, err := CaptureInterrupted(ctx, s.Harness, s.Home, s.Workspace, s.Thread, s.Unended, s.IncludeIgnored, limit, s.Scratch...)
	if err != nil || s.InstructionDigest == "" {
		return err
	}
	if err = ValidateContinuity(data, s.Harness, s.InstructionDigest, limit); err != nil {
		return RefuseState(fmt.Errorf("checkpoint: %w", err))
	}
	return nil
}
