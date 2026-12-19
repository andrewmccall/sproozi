package home

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/work"
)

// executorsFile records the remote executors this service has reached
// through kubeconfig contexts, so it reaches them again after the CLI exits
// and after a restart.
const executorsFile = "executors.json"

type executorRecords struct {
	Version   int                        `json:"version"`
	Executors map[string]remote.Executor `json:"executors"`
}

// openExecutors builds a client for every recorded executor. It contacts no
// cluster, so the service starts while a cluster is unreachable.
func (s *Service) openExecutors() error {
	s.remotes = map[string]*remote.Client{}
	s.workSources = map[string]WorkSource{}
	data, err := readPrivate(filepath.Join(s.config.Directory, executorsFile), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var records executorRecords
	if err = decode(data, &records); err != nil || records.Version != 1 {
		return fmt.Errorf("home: %s is not a valid record of cluster executors; move it aside to start without them",
			filepath.Join(s.config.Directory, executorsFile))
	}
	for _, name := range slices.Sorted(maps.Keys(records.Executors)) {
		e := records.Executors[name]
		if e.Name != name {
			return fmt.Errorf("home: %s records %q under the name %q", executorsFile, e.Name, name)
		}
		if err = s.addExecutor(e); err != nil {
			return err
		}
	}
	return nil
}

// addExecutor registers a client for a newly recorded executor as a
// placement and a work source.
func (s *Service) addExecutor(e remote.Executor) error {
	if problem := s.executorNameProblem(e.Name); problem != "" {
		return errors.New("home: " + problem)
	}
	client, err := remote.NewClient(e)
	if err != nil {
		return err
	}
	return s.registerExecutor(e.Name, client, s.sourceOf(client))
}

// sourceOf is the remote work catalogue an executor's client reaches.
func (s *Service) sourceOf(client *remote.Client) WorkSource {
	if s.workSourceOf != nil {
		return s.workSourceOf(client)
	}
	return work.ClientFor(client)
}

// registerExecutor makes an executor's client a placement and its work
// catalogue a work source.
func (s *Service) registerExecutor(name string, client *remote.Client, source WorkSource) error {
	if s.remotes == nil {
		s.remotes = map[string]*remote.Client{}
	}
	if s.workSources == nil {
		s.workSources = map[string]WorkSource{}
	}
	if s.coordinator != nil {
		if err := s.coordinator.AddPlacement(name, client); err != nil {
			return err
		}
		if s.config.Local.ProfileDirectory != "" {
			client.SetProfileSource(s.coordinator.ProfileArchive)
		}
	}
	client.SetHomeLimit(s.config.Local.MaxCheckpointBytes)
	s.remotes[name] = client
	s.placements[name] = client
	s.workSources[name] = source
	return nil
}

// reachPullSource records again the executor an unfinished pull began with,
// once this service no longer records it, from a selection the pull names.
// The executor must report the name the pull recorded and still hold this
// pull: its export for the pull's operation must match the one saved here.
// Repeating BeginExport with that operation changes nothing on the executor,
// whether the pull there is begun or claimed; if another machine's unclaimed
// pull replaced this one, it replaces that one back. Nothing is recorded otherwise,
// and nothing is claimed from an executor that has not passed. A pull whose
// executor is still recorded, or that is finished, needs nothing.
func (s *Service) reachPullSource(ctx context.Context, id string, sel remote.Selection) error {
	unlock, err := s.lockSession(id)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := s.readCatalog(id)
	if err != nil || r.Claimed || s.workSource(r.Source) != nil {
		return err
	}
	e, err := s.discover(ctx, sel)
	if err != nil {
		return rejectedError(err.Error())
	}
	if e.Name != r.Source {
		return rejectedError(fmt.Sprintf("home: this context reaches the cluster executor %q, but the pull of "+
			"session %s began with %q; pass a context that reaches %q, and nothing was changed", e.Name, id,
			r.Source, r.Source))
	}
	if err = e.CheckpointProblem(s.config.Local.MaxCheckpointBytes); err != nil {
		return rejectedError(err.Error())
	}
	if problem := s.executorNameProblem(e.Name); problem != "" {
		return rejectedError(problem)
	}
	client, err := remote.NewClient(e)
	if err != nil {
		return err
	}
	source := s.sourceOf(client)
	exported, err := source.BeginExport(ctx, id, r.Operation)
	if claimRefused(err) || err == nil && !sameExportSource(exported, r.Original) {
		client.Close()
		return rejectedError(fmt.Sprintf("home: the cluster executor %q this context reaches does not hold the pull "+
			"of session %s: it may be a different cluster's executor of the same name, or the cluster no longer "+
			"holds the session; nothing was changed", e.Name, id))
	}
	if err != nil {
		client.Close()
		return err
	}
	s.remoteMu.Lock()
	defer s.remoteMu.Unlock()
	if s.remotes[e.Name] != nil {
		// Another command recorded it meanwhile.
		client.Close()
		return nil
	}
	if err = s.registerExecutor(e.Name, client, source); err != nil {
		return err
	}
	return s.saveExecutors()
}

// executorNameProblem refuses an executor name that would shadow this machine.
func (s *Service) executorNameProblem(name string) string {
	if name == LocalAlias || s.localPlacementName(name) {
		return fmt.Sprintf("the cluster executor is named %q, which is this machine's own name; "+
			"ask the administrator to give it another placementName", name)
	}
	if problem := ExecutorNameProblem(name); problem != "" {
		return "the cluster executor's name " + problem + "; ask the administrator to change its placementName"
	}
	return ""
}

func (s *Service) localPlacementName(name string) bool {
	for _, stack := range s.stacks {
		if stack.config.Name == name {
			return true
		}
	}
	return name == s.config.Local.Name
}

// reachExecutor finds the executor a context selects, from this service's own
// environment, so exec credential plugins run here. It checks the checkpoint
// limit, records the executor and returns its name. A known name is pointed at
// the new selection: the executor's name, not the context, identifies it.
func (s *Service) reachExecutor(ctx context.Context, sel remote.Selection) (string, error) {
	e, err := s.discover(ctx, sel)
	if err != nil {
		return "", rejectedError(err.Error())
	}
	if err = e.CheckpointProblem(s.config.Local.MaxCheckpointBytes); err != nil {
		return "", rejectedError(err.Error())
	}
	if problem := s.executorNameProblem(e.Name); problem != "" {
		return "", rejectedError(problem)
	}
	s.remoteMu.Lock()
	defer s.remoteMu.Unlock()
	if existing := s.remotes[e.Name]; existing != nil {
		if err = existing.Update(e); err != nil {
			return "", err
		}
	} else if err = s.addExecutor(e); err != nil {
		return "", err
	}
	return e.Name, s.saveExecutors()
}

// saveExecutors writes every recorded executor; remoteMu is held.
func (s *Service) saveExecutors() error {
	records := executorRecords{Version: 1, Executors: map[string]remote.Executor{}}
	for name, client := range s.remotes {
		records.Executors[name] = client.Executor()
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.config.Directory, executorsFile, data)
}

// workSource finds a recorded executor's remote work catalogue.
func (s *Service) workSource(name string) WorkSource {
	s.remoteMu.RLock()
	defer s.remoteMu.RUnlock()
	return s.workSources[name]
}

// placementsSnapshot copies the placements under remoteMu, so a caller can
// call into each without holding the lock while executor discovery adds one.
func (s *Service) placementsSnapshot() map[string]session.Placement {
	s.remoteMu.RLock()
	defer s.remoteMu.RUnlock()
	return maps.Clone(s.placements)
}

// placement finds a destination by name: a local placement or a recorded executor.
func (s *Service) placement(name string) session.Placement {
	s.remoteMu.RLock()
	defer s.remoteMu.RUnlock()
	return s.placements[name]
}

// pullRetained reports a pull this service already began, which continues
// with its recorded source whatever context the retry names.
func (s *Service) pullRetained(id string) bool {
	_, err := s.readCatalog(id)
	return err == nil
}
