package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A container that someone removed, as docker container prune does after the computer
// restarts, has no running writer. Docker says the same of a container that it never
// had, so a visit's container counts as removed only on the Docker that ran it, and
// while no container that the visit didn't record could write in its place (ADR 0020).

// errOtherDocker refuses what rests on a container that this Docker may never have had.
var errOtherDocker = errors.New("docker has neither this session's containers nor its volume, and nothing shows that it is the " +
	"Docker that ran them. Another Docker context was probably selected, or dockerSocket in config.json names another Docker: " +
	"select the one that ran the session and repeat the command")

// exitUnknown is the exit code of a container that was removed before it was read.
const exitUnknown = -1

// removed reports whether i, a container of r that Docker doesn't find, was removed.
// It is false when Docker does have it.
func (p *Placement) removed(ctx context.Context, r placementRecord, i Instance) (bool, error) {
	if err := p.sameDocker(ctx, r); err != nil {
		return false, err
	}
	// Docker still has a container under that ID, which it failed to read, or which
	// is now another's.
	filters := []string{"id=" + i.ID, "label=" + ownerLabel + "=" + i.Execution}
	if r.Volume != nil {
		filters = append(filters, "volume="+r.Volume.Name)
	}
	known := map[string]bool{}
	for _, own := range []*Instance{r.Agent, r.Helper, r.Anchor, r.Holder} {
		if own != nil {
			known[own.ID] = true
		}
	}
	found := false
	for _, filter := range filters {
		ids, err := p.engine.containers(ctx, filter)
		if err != nil {
			return false, err
		}
		for _, id := range ids {
			if !known[id] {
				return false, fmt.Errorf("docker container %.12s belongs to this session and is none that it started", id)
			}
		}
		found = found || slices.Contains(ids, i.ID)
	}
	return !found, nil
}

// sameDocker proves that Docker is the one that ran r: it has the visit's own volume,
// or the identity that was recorded before the first container was created.
func (p *Placement) sameDocker(ctx context.Context, r placementRecord) error {
	if r.Volume != nil {
		if found, err := p.engine.hasVolume(ctx, *r.Volume); err != nil || found {
			return err
		}
	}
	id, err := p.engine.DaemonID(ctx)
	if err != nil {
		return err
	}
	if r.Daemon == "" || id != r.Daemon {
		return errOtherDocker
	}
	return nil
}

// observe is the engine's observation of i, where a removed container has ended.
func (p *Placement) observe(ctx context.Context, r placementRecord, i Instance) (Observation, error) {
	state, err := p.engine.Observe(ctx, i)
	if err == nil {
		return state, nil
	}
	gone, goneErr := p.removed(ctx, r, i)
	if goneErr != nil || !gone {
		return state, errors.Join(err, goneErr)
	}
	return Observation{Instance: i, Status: exitedStatus, ExitCode: exitUnknown}, nil
}

// end stops i, or finds it removed.
func (p *Placement) end(ctx context.Context, r placementRecord, i Instance) error {
	err := p.engine.Stop(ctx, i)
	if err == nil {
		return nil
	}
	gone, goneErr := p.removed(ctx, r, i)
	if goneErr == nil && gone {
		return nil
	}
	return errors.Join(err, goneErr)
}

// DaemonID is the identity that the Docker daemon keeps for as long as it keeps its
// containers and volumes.
func (e *Engine) DaemonID(ctx context.Context) (string, error) {
	data, err := e.command(ctx, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if id == "" || len(id) > 200 || len(strings.Fields(id)) != 1 {
		return "", errors.New("docker does not say which daemon it is")
	}
	return id, nil
}

// containers are the IDs of all containers that match filter, running or not.
func (e *Engine) containers(ctx context.Context, filter string) ([]string, error) {
	data, err := e.command(ctx, containerCommand, "ls", "--all", "--no-trunc", "--filter", filter, "--format", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(data))
	for _, id := range ids {
		if !objectID.MatchString(id) {
			return nil, errors.New("docker returned an invalid container ID")
		}
	}
	return ids, nil
}

// hasVolume reports whether Docker has exactly the volume v. Another one under its
// name is an error.
func (e *Engine) hasVolume(ctx context.Context, v Volume) (bool, error) {
	data, err := e.command(ctx, volumeCommand, "ls", "--quiet", "--filter", "name="+v.Name)
	if err != nil || !slices.Contains(strings.Fields(string(data)), v.Name) {
		return false, err
	}
	_, err = e.volume(ctx, v)
	return err == nil, err
}
