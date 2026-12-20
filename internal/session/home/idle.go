package home

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	budgetfile "github.com/andrewmccall/sproozi/internal/budget/file"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	runtimedocker "github.com/andrewmccall/sproozi/internal/runtime/docker"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/work"
)

// Idle is a state directory that no service serves. While it is held, none
// can start on it, so no session can either.
type Idle struct {
	service *Service
	stacks  []*localStack
}

// idlePlacement stands for a local placement in a held directory, whose
// journals are only read; nothing calls it.
type idlePlacement struct{ session.Placement }

// HoldIdle takes the state directory's owner locks without contacting Docker
// or a cluster, opening a listener or reading a credential. A service that
// was told to stop keeps them for a moment after its socket is gone, so it
// waits while one holds the directory, until ctx ends.
func HoldIdle(ctx context.Context, c Config) (*Idle, error) {
	for {
		idle, err := holdIdle(c)
		if !errors.Is(err, privatefs.ErrLocked) {
			return idle, err
		}
		select {
		case <-ctx.Done():
			return nil, anotherDaemon(c.Directory)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func holdIdle(c Config) (*Idle, error) {
	stacks, err := localConfigs(c)
	if err != nil {
		return nil, err
	}
	placements := map[string]session.Placement{}
	for _, stack := range stacks {
		placements[stack.config.Name] = idlePlacement{}
	}
	s := &Service{config: c}
	// The ledger's lock is the first one Open takes, so a service that starts
	// meanwhile stops before it opens or records anything else.
	if s.ledger, err = budgetfile.NewLedger(filepath.Join(c.Directory, "accounting")); err != nil {
		return nil, err
	}
	s.coordinator, err = session.Open(filepath.Join(c.Directory, journalDirectory), placements, MaxCheckpointBytes)
	if err != nil {
		return nil, errors.Join(err, s.ledger.Close())
	}
	return &Idle{service: s, stacks: stacks}, nil
}

// ImageUses lists the sessions in the directory that need the configured
// native image. unremoved counts finished visits whose containers or
// workspace are still recorded as present; until the service has removed
// them, it refuses to start with another image.
func (i *Idle) ImageUses() (uses []ImageUse, unremoved int, err error) {
	statuses, err := i.service.Sessions(work.SessionQuery{})
	if err != nil {
		return nil, 0, err
	}
	for index, stack := range i.stacks {
		dir := filepath.Join(i.service.config.Directory, stackDirectory("docker", index, stack.config.Name))
		records, err := runtimedocker.LiveRecords(dir)
		if err != nil {
			return nil, 0, err
		}
		unremoved += records
	}
	return ImageUses(i.service.config, statuses), unremoved, nil
}

// Close lets a service start on the directory again.
func (i *Idle) Close() error {
	return errors.Join(i.service.coordinator.Close(), i.service.ledger.Close())
}

// ImageUse is a session that keeps the native image from changing.
type ImageUse struct {
	ID    string
	Phase Phase
	// Command is the session command after which it no longer does, or "" for one
	// that can't be used now.
	Command string
}

// ImageUses lists the sessions among statuses that need the native image c
// names (ADR 0029): every one that is not stopped, because its containers
// run, or may run, that image; and one stopped on this machine, because the
// conversation it kept was written by that image's agent. A cancelled session
// never runs again. An unfinished pull, and a session stopped in a cluster,
// kept a conversation another image wrote, and resume here in whichever image
// this machine then has.
func ImageUses(c Config, statuses []Status) []ImageUse {
	local := map[string]bool{c.Local.Name: true}
	for _, h := range c.Harnesses {
		local[h.Name] = true
	}
	var uses []ImageUse
	for _, s := range statuses {
		use := ImageUse{ID: s.ID, Phase: Phase(s.Phase)}
		switch use.Phase {
		case PhaseImporting, Phase(session.PhaseCancelled):
			continue
		case PhaseNeedsUpdate, PhaseUnusable:
		case PhaseDamaged:
			use.Command = "rm"
		case PhaseRetained, PhaseFailed, Phase(session.PhaseIdle):
			if !local[s.Placement] {
				continue
			}
			use.Command = "rm"
		case Phase(session.PhaseActive):
			use.Command = ActionCancel
			if !local[s.Placement] {
				// Stopping it there keeps its work and frees this image.
				use.Command = ActionStop
			}
		default:
			use.Command = ActionCancel
		}
		uses = append(uses, use)
	}
	return uses
}
