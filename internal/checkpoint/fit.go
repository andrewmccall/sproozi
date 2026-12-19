package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall"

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
	case FitSaves, FitOverLimit, FitTooLarge, FitDamaged:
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
}

// Check captures the selection as a stop would, with the limit a stop would
// apply, and keeps only what came of it. What that limit refuses it measures
// against most, the highest limit a person can set. Writers may still run, so
// the result is a forecast: the stop's own capture decides. An error means that
// the check itself failed.
func Check(ctx context.Context, s Selection, limit, most int64) (Fit, error) {
	err := s.try(ctx, limit)
	if err == nil {
		return FitSaves, nil
	}
	if errors.Is(err, syscall.ENOSPC) && s.needsMore(ctx, limit, most) {
		return FitOverLimit, nil
	}
	if !errors.Is(err, ErrStateRefused) {
		return "", err
	}
	if tooLarge(err) && limit < most {
		if err = s.measure(ctx, most); err == nil {
			return FitOverLimit, nil
		}
	}
	switch {
	case !errors.Is(err, ErrStateRefused):
		return "", err
	case tooLarge(err):
		return FitTooLarge, nil
	}
	return FitDamaged, nil
}

// needsMore says whether the selection needs more than limit and no more than
// most. It stands in for a check that had no room for its copy of Git's objects,
// and may say so of work that fits (workspace.MeasureStopped).
func (s Selection) needsMore(ctx context.Context, limit, most int64) bool {
	h, err := harness.Managed(s.Harness)
	if err != nil {
		return false
	}
	state, err := h.CaptureState(s.Home, s.Workspace, s.Thread, s.Unended, most)
	if err != nil {
		return false
	}
	files, err := workspace.MeasureStopped(ctx, s.Workspace, s.IncludeIgnored, most)
	size := encodedSize(int64(state.Size()) + files)
	return err == nil && size > limit && size <= most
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
	files, err := workspace.CaptureStopped(ctx, s.Workspace, s.IncludeIgnored, limit-size)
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

func (s Selection) try(ctx context.Context, limit int64) error {
	data, _, err := CaptureInterrupted(ctx, s.Harness, s.Home, s.Workspace, s.Thread, s.Unended, s.IncludeIgnored, limit)
	if err != nil || s.InstructionDigest == "" {
		return err
	}
	if err = ValidateContinuity(data, s.Harness, s.InstructionDigest, limit); err != nil {
		return RefuseState(fmt.Errorf("checkpoint: %w", err))
	}
	return nil
}
