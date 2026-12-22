package docker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
	"github.com/andrewmccall/sproozi/internal/workspace"

	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/google/uuid"
)

const fixtureInstructions = "Approved test instructions."
const (
	modelFixtureCapability  = "model"
	threadField             = "threadId"
	stateField              = "state"
	typeField               = "type"
	containerFixtureCommand = "container"
)

const fixtureThread = "01234567-89ab-cdef-0123-456789abcdef"

type fakeContainer struct {
	ID, Image, Name string
	// restored: the helper acknowledged a restore, or took one over.
	restored bool
	Config   struct {
		User            string
		Cmd, Entrypoint []string
		Labels          map[string]string
	}
	HostConfig struct {
		NetworkMode                         string
		ReadonlyRootfs, Privileged          bool
		CapDrop, CapAdd, SecurityOpt, Binds []string
		Memory, MemorySwap, NanoCpus        int64
		PidsLimit                           *int64
		Tmpfs                               map[string]string
	}
	Mounts []struct {
		Type, Name, Destination string
		RW                      bool
	}
	State struct {
		Running  bool
		Status   string
		Pid      int
		ExitCode int
	}
	nativeState harness.NativeState
	configured  []byte
	// logs is the container's output, where the supervisor's exit report is.
	logs []byte
}
type fakeDocker struct {
	// remote is the supervisor's answer to a remote-control operation.
	remote *harness.RemoteStatus
	// v032 makes the supervisor refuse what one of v0.3.2 doesn't know.
	v032 bool
	// olderHelper makes the checkpoint helper one from before 0.4.0.
	olderHelper bool
	// volumeEmptied: the volume is memory that ended with its containers, so a new
	// helper finds nothing to take over.
	volumeEmptied bool
	// held and emptied model a volume as memory, as Docker's tmpfs is: one that a
	// running container mounted is emptied once none does.
	held, emptied map[string]bool
	// adoptFails is how many of the next adopts fail as a passing failure would.
	adoptFails int
	// helperSaysRelease lets helper answer which release it is.
	helperSaysRelease bool
	// stalled, when set, is told of a request for remote control that the
	// supervisor then never answers.
	stalled chan struct{}
	// prepareFails is what the helper's restore of a visit's input fails with.
	prepareFails error
	// helper, when set, answers the checkpoint helper's captures.
	helper     func(ctx context.Context, args []string) ([]byte, error)
	containers map[string]*fakeContainer
	volumes    map[string]map[string]any
	// started counts each container's starts.
	started map[string]int
	next    int
	capture []byte
	// moved is the conversation the supervisor reports instead of the
	// launch's, as after /clear.
	moved                                    string
	failStop, failCapture, failActivationAck bool
	// now is the engine's clock, the placement's, by which a checkpoint helper
	// ends itself as the real one does.
	now func() time.Time
	// captureExit makes the capture helper end with that code.
	captureExit int
	// pendingQuiesce says that a turn still runs when the stop asks.
	pendingQuiesce bool
	// cliFails makes the docker CLI itself fail the capture with code 1.
	cliFails bool
	// failLogs makes reading a container\'s output fail.
	failLogs                bool
	failRemove              bool
	rejectNativeActivation  bool
	quiesceAcknowledgesOnly bool
	lostQuiesceAck          bool
	// lostFinishAck makes the helper end on finish and the exec then fail,
	// as a docker exec does when the container's main process exits first.
	lostFinishAck bool
	// turnless makes the supervisor report a first visit with no native
	// conversation and stop it without one.
	turnless bool
	// dialog is what an active supervisor says a stop would wait for.
	dialog         string
	quiesceStarted chan struct{}
	completeTurn   <-chan struct{}
	calls          []string
	// savedSessions is the label of the agent image; empty for one before 0.4.0.
	savedSessions string
	// daemon is the identity of this Docker.
	daemon string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{daemon: "this-docker", savedSessions: strconv.Itoa(checkpoint.FormatVersion), containers: map[string]*fakeContainer{}, volumes: map[string]map[string]any{}}
}

// running reports a present, running container. A removed container is not
// running; tests that need its absence assert that separately.
func (f *fakeDocker) running(id string) bool {
	c := f.containers[id]
	return c != nil && c.State.Running
}
func (f *fakeDocker) run(ctx context.Context, input []byte, _ int, args []string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	f.endHelpers()
	f.settleVolumes()
	switch args[0] {
	case volumeCommand:
		return f.volumeCommand(args)
	case createCommand:
		return f.createCommand(args)
	case containerFixtureCommand:
		return f.containerCommand(args)
	case execCommand:
		return f.execCommand(ctx, args, input)
	case "run":
		return nil, nil
	case "info":
		return []byte(f.daemon + "\n"), nil
	case "image":
		return []byte(f.savedSessions + "\n"), nil
	}
	return nil, errors.New("unexpected Docker command")
}

// settleVolumes empties each volume that a running container held and none holds now.
func (f *fakeDocker) settleVolumes() {
	if f.held == nil {
		f.held, f.emptied = map[string]bool{}, map[string]bool{}
	}
	mounted := map[string]bool{}
	for _, c := range f.containers {
		for _, m := range c.Mounts {
			mounted[m.Name] = mounted[m.Name] || c.State.Running
		}
	}
	for name := range f.volumes {
		if mounted[name] {
			f.held[name] = true
		} else if f.held[name] {
			f.emptied[name] = true
		}
	}
}

// endHelpers ends each checkpoint helper whose own deadline has passed.
func (f *fakeDocker) endHelpers() {
	for _, c := range f.containers {
		if f.now == nil || !c.State.Running || len(c.Config.Cmd) != 3 || c.Config.Cmd[0] != holdCommand {
			continue
		}
		if until, err := deadline.Parse(c.Config.Cmd[2]); err != nil || until.Passed(f.now()) {
			c.State.Running, c.State.Pid, c.State.Status = false, 0, exitedStatus
		}
	}
}
func (f *fakeDocker) volumeCommand(args []string) ([]byte, error) {
	if args[1] == createCommand {
		name := args[3]
		if f.volumes[name] == nil {
			f.volumes[name] = map[string]any{"Name": name, "Driver": localVolumeDriver, "CreatedAt": "2026-10-11T12:00:00Z", "Labels": map[string]string{}, "Options": map[string]string{}}
			for i := 4; i < len(args)-1; i++ {
				if args[i] == labelFlag {
					k, v, _ := strings.Cut(args[i+1], "=")
					f.volumes[name]["Labels"].(map[string]string)[k] = v
				}
				if args[i] == "--opt" {
					k, v, _ := strings.Cut(args[i+1], "=")
					f.volumes[name]["Options"].(map[string]string)[k] = v
				}
			}
		}
		return []byte(name), nil
	}
	switch args[1] {
	case "ls":
		var names []string
		for name := range f.volumes {
			if strings.Contains(name, strings.TrimPrefix(args[4], "name=")) {
				names = append(names, name)
			}
		}
		return []byte(strings.Join(names, "\n")), nil
	case "rm":
		if f.failRemove {
			return nil, errors.New("engine volume removal failed")
		}
		if f.volumes[args[2]] == nil {
			return nil, errors.New("volume unavailable")
		}
		for _, c := range f.containers {
			for _, m := range c.Mounts {
				if m.Name == args[2] {
					return nil, errors.New("volume in use")
				}
			}
		}
		delete(f.volumes, args[2])
		return nil, nil
	}
	v := f.volumes[args[2]]
	if v == nil {
		return nil, errors.New("volume unavailable")
	}
	return json.Marshal([]any{v})
}
func (f *fakeDocker) createCommand(args []string) ([]byte, error) {
	f.next++
	c := &fakeContainer{ID: fmt.Sprintf("%064x", f.next)}
	c.State.Status = "created"
	c.Config.Labels = map[string]string{}
	c.HostConfig.Tmpfs = map[string]string{}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "sha256:") {
			c.Image = arg
			c.Config.Cmd = args[i+1:]
			break
		}
		if i+1 >= len(args) {
			return nil, errors.New("incomplete create flags")
		}
		v := args[i+1]
		i++
		number, _ := strconv.ParseInt(v, 10, 64)
		switch arg {
		case "--name":
			c.Name = "/" + v
		case labelFlag:
			k, value, _ := strings.Cut(v, "=")
			c.Config.Labels[k] = value
		case "--network":
			c.HostConfig.NetworkMode = v
		case "--read-only":
			c.HostConfig.ReadonlyRootfs = true
			i--
		case "--cap-drop":
			c.HostConfig.CapDrop = append(c.HostConfig.CapDrop, v)
		case "--cap-add":
			c.HostConfig.CapAdd = append(c.HostConfig.CapAdd, v)
		case "--security-opt":
			c.HostConfig.SecurityOpt = append(c.HostConfig.SecurityOpt, v)
		case "--user":
			c.Config.User = v
		case "--entrypoint":
			c.Config.Entrypoint = []string{v}
		case "--memory":
			c.HostConfig.Memory = number
		case "--memory-swap":
			c.HostConfig.MemorySwap = number
		case "--pids-limit":
			c.HostConfig.PidsLimit = &number
		case "--cpus":
			cpu, _ := strconv.ParseFloat(v, 64)
			c.HostConfig.NanoCpus = int64(cpu * 1e9)
		case "--tmpfs":
			k, value, _ := strings.Cut(v, ":")
			c.HostConfig.Tmpfs[k] = value
		case "--mount":
			var name, target string
			rw := true
			for field := range strings.SplitSeq(v, ",") {
				if source, ok := strings.CutPrefix(field, "source="); ok {
					name = source
				}
				if destination, ok := strings.CutPrefix(field, "target="); ok {
					target = destination
				}
				rw = rw && field != "readonly"
			}
			c.Mounts = append(c.Mounts, struct {
				Type, Name, Destination string
				RW                      bool
			}{volumeCommand, name, target, rw})
		}
	}
	f.containers[c.ID] = c
	return []byte(c.ID), nil
}
func (f *fakeDocker) containerCommand(args []string) ([]byte, error) {
	if args[1] == "ls" && !strings.HasPrefix(args[5], "name=") {
		return []byte(strings.Join(f.matching(args[5]), "\n")), nil
	}
	if args[1] == "ls" {
		filter := strings.TrimSuffix(strings.TrimPrefix(args[5], "name=^/"), "$")
		for _, c := range f.containers {
			if c.Name == "/"+filter {
				return []byte(c.ID), nil
			}
		}
		return nil, nil
	}
	c := f.containers[args[len(args)-1]]
	if c == nil {
		return nil, errors.New("container unavailable")
	}
	switch args[1] {
	case "inspect":
		return json.Marshal([]any{c})
	case "logs":
		if f.failLogs {
			return nil, errors.New("docker logs unavailable")
		}
		return c.logs, nil
	case "start":
		if f.started == nil {
			f.started = map[string]int{}
		}
		f.started[c.ID]++
		c.State.Running = true
		c.State.Status = "running"
		c.State.Pid = f.next + 10
		return []byte(c.ID), nil
	case "stop":
		if f.failStop {
			return nil, errors.New("engine stop failed")
		}
		if c.State.Running {
			// A supervisor stopped from outside reports why, as the real
			// one does on SIGTERM.
			c.logs = append(c.logs, []byte(harness.NativeExitReportPrefix+`{"code":-1,"cause":"terminated"}`+"\n")...)
		}
		c.State.Running = false
		c.State.Status = exitedStatus
		c.State.Pid = 0
		return []byte(c.ID), nil
	case "rm":
		if f.failRemove {
			return nil, errors.New("engine container removal failed")
		}
		if c.State.Running {
			return nil, errors.New("container is running")
		}
		delete(f.containers, c.ID)
		return nil, nil
	}
	return nil, errors.New("unexpected fixture operation")
}

// matching are the containers with an ID, a label, or a volume mounted.
func (f *fakeDocker) matching(filter string) []string {
	var ids []string
	label, value, _ := strings.Cut(strings.TrimPrefix(filter, "label="), "=")
	for id, c := range f.containers {
		mounted := slices.ContainsFunc(c.Mounts, func(m struct {
			Type, Name, Destination string
			RW                      bool
		}) bool {
			return "volume="+m.Name == filter
		})
		if mounted || filter == "id="+id || c.Config.Labels[label] == value && value != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// finish ends the helper container c, as the helper does on finish, and
// reports what the exec does.
func (f *fakeDocker) finish(c *fakeContainer) error {
	c.State.Running = false
	c.State.Status = exitedStatus
	c.State.Pid = 0
	if f.lostFinishAck {
		return exitCoded(137)
	}
	return nil
}

// quiesce ends container c as the supervisor's graceful stop does.
func (f *fakeDocker) quiesce(ctx context.Context, c *fakeContainer, op string) ([]byte, error) {
	if f.pendingQuiesce {
		return json.Marshal(harness.NativeReply{Op: harness.NativeQuiesce, State: c.nativeState, ThreadID: fixtureThread,
			Waiting: "the native turn to complete"})
	}
	if f.turnless {
		c.State.Running, c.State.Status, c.State.Pid = false, exitedStatus, 0
		return json.Marshal(map[string]any{"op": op, stateField: harness.NativeStopped, "turnless": true})
	}
	if f.quiesceStarted != nil {
		close(f.quiesceStarted)
		select {
		case <-f.completeTurn:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.quiesceAcknowledgesOnly {
		return json.Marshal(map[string]any{"op": op, stateField: harness.NativeStopped, threadField: cmp.Or(f.moved, fixtureThread)})
	}
	c.State.Running = false
	c.State.Status = exitedStatus
	c.State.Pid = 0
	if f.lostQuiesceAck {
		return nil, errors.New("lost quiesce acknowledgement")
	}
	return json.Marshal(map[string]any{"op": op, stateField: harness.NativeStopped, threadField: cmp.Or(f.moved, fixtureThread)})
}

// helperCommand answers a checkpoint helper's command.
func (f *fakeDocker) helperCommand(ctx context.Context, c *fakeContainer, args []string, input []byte) ([]byte, error) {
	switch args[0] {
	case checkpoint.PrepareCommand:
		if f.prepareFails != nil {
			return nil, f.prepareFails
		}
		meta, err := checkpoint.Inspect(input, 1<<20)
		if err != nil {
			return nil, err
		}
		c.restored = true
		return json.Marshal(checkpoint.Acknowledgement{Harness: harness.NativeKind(args[2]), ThreadID: meta.ThreadID,
			SHA256: fmt.Sprintf("%x", sha256.Sum256(input))})
	case checkpoint.VersionCommand:
		// A helper that the test answers for says itself whether it is an earlier one.
		if f.helper != nil && f.helperSaysRelease {
			if _, err := f.helper(ctx, args); errors.As(err, new(unknownCommand)) {
				return nil, err
			}
		}
		if f.olderHelper {
			return nil, unknownCommand{}
		}
		return []byte(strconv.Itoa(checkpoint.FormatVersion) + "\n"), nil
	case checkpoint.CheckCommand:
		if f.dialog == "" {
			return json.Marshal(workspace.Omissions{})
		}
		return json.Marshal(workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: ".git", Reason: "an unfinished merge"}}})
	case checkpoint.AdoptCommand:
		if f.adoptFails > 0 {
			f.adoptFails--
			return nil, exitCoded(1)
		}
		if f.volumeEmptied || slices.ContainsFunc(c.Mounts, func(m struct {
			Type, Name, Destination string
			RW                      bool
		}) bool {
			return f.emptied[m.Name]
		}) {
			return nil, exitCoded(checkpoint.ExitNothingToTakeOver)
		}
		c.restored = true
		return nil, nil
	case checkpoint.CaptureCommand, olderCapture:
		// A helper saves only a restore that it acknowledged itself, or took over.
		if !c.restored {
			return nil, exitCoded(checkpoint.ExitCaptureFailed)
		}
		switch {
		case f.helper != nil:
			return f.helper(ctx, args)
		case f.failCapture:
			return nil, errors.New("capture failed")
		case f.cliFails:
			return nil, cliFailure{}
		case f.captureExit != 0:
			return nil, exitCoded(f.captureExit)
		}
		return f.capture, nil
	case "finish":
		return nil, f.finish(c)
	}
	return nil, errors.New("unexpected helper command")
}

// olderCapture is how a helper before 0.4.0 saved a visit.
const olderCapture = "capture-stopped"

func (f *fakeDocker) execCommand(ctx context.Context, args []string, input []byte) ([]byte, error) {
	c := f.containers[args[2]]
	if c == nil || !c.State.Running {
		return nil, errors.New("exec unavailable")
	}
	op := args[4]
	if args[3] == networkCommandPath {
		return nil, nil
	}
	if args[3] == checkpointCommandPath {
		return f.helperCommand(ctx, c, args[4:], input)
	}
	switch op {
	case "configure":
		if f.v032 && bytes.Contains(input, []byte(`"remoteName"`)) {
			return nil, errors.New(`docker fixed operation failed: exit status 1: json: unknown field "remoteName"`)
		}
		if c.configured != nil && !strings.EqualFold(string(c.configured), string(input)) {
			return nil, errors.New("configuration changed")
		}
		c.configured = append([]byte{}, input...)
		c.nativeState = harness.NativePrepared
	case "activate":
		if f.rejectNativeActivation {
			return json.Marshal(map[string]any{"Error": "native version gate rejected activation", stateField: harness.NativePrepared})
		}
		c.nativeState = harness.NativeActive
		if f.failActivationAck {
			f.failActivationAck = false
			return nil, errors.New("activation acknowledgement lost")
		}
	case string(harness.NativeRemoteOn), string(harness.NativeRemoteOff):
		if f.v032 {
			return nil, errors.New("docker fixed operation failed: exit status 1: unknown native session operation")
		}
		if f.stalled != nil {
			f.stalled <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return json.Marshal(harness.NativeReply{Op: harness.NativeOp(op), State: c.nativeState, Remote: f.remote})
	case "gate":
		c.nativeState = harness.NativeStopping
	case "status":
		if f.turnless {
			return json.Marshal(map[string]any{"op": op, stateField: c.nativeState, "turnless": true})
		}
		return json.Marshal(map[string]any{"op": op, stateField: c.nativeState, threadField: cmp.Or(f.moved, fixtureThread),
			"waiting": f.dialog})
	case string(harness.NativeQuiesce):
		return f.quiesce(ctx, c, op)
	}
	var launch harness.NativeLaunch
	if err := json.Unmarshal(c.configured, &launch); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"op": op, stateField: c.nativeState, threadField: launch.ThreadID})
}

type fakeAuthority struct {
	engine                 *fakeDocker
	active, revoked, bound bool
	sealFail               bool
	init, activate, seals  int
	activateErr, revokeErr error
	remote                 bool
}

func (a *fakeAuthority) InitializeAllocation(context.Context, session.Launch, session.Incarnation) (NativeAccess, error) {
	a.init++
	return NativeAccess{Env: []string{"PATH=/usr/bin:/bin"}, ClientConfig: &harness.NativeClientConfig{MCPGateway: "https://sproozi-gateway.test"}}, nil
}
func (a *fakeAuthority) Activate(context.Context, session.Launch, session.Incarnation) error {
	if a.activateErr != nil {
		return a.activateErr
	}
	if a.revoked {
		return errors.New("authority already revoked")
	}
	a.active = true
	a.activate++
	return nil
}
func (a *fakeAuthority) Revoke(context.Context, session.Launch, session.Incarnation) error {
	if a.init == 0 {
		return ErrGrantMissing
	}
	if a.revokeErr != nil {
		return a.revokeErr
	}
	a.revoked = true
	a.active = false
	return nil
}
func (a *fakeAuthority) BindNative(_ context.Context, l session.Launch, _ session.Incarnation, id string) error {
	if l.ThreadID != "" || id != fixtureThread && id != interrupted.Thread {
		return errors.New("invalid first binding")
	}
	a.bound = true
	return nil
}
func (a *fakeAuthority) SetRemote(_ context.Context, _ session.Launch, _ session.Incarnation, on bool) error {
	if on && !a.active {
		return errors.New("remote control of an inactive visit")
	}
	a.remote = on
	return nil
}
func (a *fakeAuthority) Seal(_ context.Context, _ session.Launch, i session.Incarnation) (map[string]budget.TrustedUsage, error) {
	a.seals++
	// A container that is gone runs nothing.
	if c := a.engine.containers[i.ResourceUID]; c != nil && c.State.Running {
		return nil, errors.New("sealed before actual stop")
	}
	if a.sealFail {
		return nil, errors.New("ledger unavailable")
	}
	return map[string]budget.TrustedUsage{modelFixtureCapability: {Units: 17, CostMicros: 23}}, nil
}
func fixtureConfig() PlacementConfig {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(fixtureInstructions)))
	limits := ResourceLimits{MemoryBytes: 128 << 20, CPUMilli: 500, PIDs: 64}
	return PlacementConfig{Harness: harness.NativeCodex, Name: localVolumeDriver, NativeImageID: "sha256:" + strings.Repeat("a", 64), HelperImageID: "sha256:" + strings.Repeat("b", 64), AnchorImageID: "sha256:" + strings.Repeat("c", 64), NetworkName: fixtureBridge, GatewayIPv4: "192.168.65.254", GatewayPort: 8844, Instructions: fixtureInstructions, InstructionDigest: hash, AgentLimits: limits, HelperLimits: limits, AnchorLimits: limits, VolumeBytes: 64 << 20, MaxCheckpointBytes: 1 << 20, RetainedBytes: 8 << 20}
}

// builtArtifact is the stopped checkpoint every test starts from. Its Git
// capture is slow, so it is built once per test binary.
var builtArtifact struct {
	once  sync.Once
	built bool
	data  []byte
}

func fixtureArtifact(t *testing.T) []byte {
	t.Helper()
	builtArtifact.once.Do(func() {
		builtArtifact.data = buildFixtureArtifact(t, fixtureThread)
		builtArtifact.built = true
	})
	if !builtArtifact.built {
		t.Fatal("fixture checkpoint failed to build in another test")
	}
	return bytes.Clone(builtArtifact.data)
}

func buildFixtureArtifact(t *testing.T, thread string) []byte {
	t.Helper()
	return paddedArtifact(t, thread, 0, 1<<20)
}

// paddedArtifact is buildFixtureArtifact's session with a working file of padding
// bytes beside it, saved with room.
func paddedArtifact(t *testing.T, thread string, padding int, room int64) []byte {
	t.Helper()
	root := testutil.PrivateDir(t)
	repo := filepath.Join(root, "repository")
	if err := testutil.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git fixture: %v %s", err, out)
		}
	}
	git("init")
	if err := testutil.WriteFile(filepath.Join(repo, "fact.txt"), []byte("fixture fact\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "fact.txt")
	git("-c", "maintenance.auto=false", "commit", "-m", "fixture")
	home := filepath.Join(root, "codex")
	dir := filepath.Join(home, "sessions", "2026", "10", "11")
	if err := testutil.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{typeField: "session_meta", "payload": map[string]any{"id": thread, "cli_version": "0.161.0", "cwd": repo}})
	// Begun from an app, so without the approved instructions.
	dev, _ := json.Marshal(map[string]any{typeField: "response_item", "payload": map[string]any{typeField: "message", "role": "developer", "content": []map[string]string{{typeField: "input_text", "text": "An app's own instructions."}}}})
	journal := string(meta) + "\n" + string(dev) + `\n`
	journal = strings.TrimSuffix(journal, `\n`) + "\n" + `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-one"}}` + "\n"
	journal += `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-one"}}` + "\n"
	if err := testutil.WriteFile(filepath.Join(dir, "rollout-2026-10-11T12-00-00-"+thread+".jsonl"), []byte(journal), 0600); err != nil {
		t.Fatal(err)
	}
	// Zeros, which pack to almost nothing: the save is large only once restored.
	if padding > 0 {
		if err := testutil.WriteFile(filepath.Join(repo, "padding"), make([]byte, padding), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, _, err := savedsession.Capture(context.Background(), harness.NativeCodex, home, repo, thread, nil, room)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// freshWorkspace is what a first visit starts from.
// Its restore and capture run Git dozens of times, so it too is built once per test
// binary.
func freshWorkspace(t *testing.T) []byte {
	t.Helper()
	builtWorkspace.once.Do(func() {
		repo, err := savedsession.Restore(t.Context(), fixtureArtifact(t), filepath.Join(testutil.PrivateDir(t), "session"), 1<<20)
		if err == nil {
			builtWorkspace.data, err = checkpoint.CaptureLocal(t.Context(), repo, nil, 1<<20, 1<<20)
		}
		builtWorkspace.built = err == nil
		if err != nil {
			t.Error(err)
		}
	})
	if !builtWorkspace.built {
		t.Fatal("the fresh workspace failed to build in another test")
	}
	return bytes.Clone(builtWorkspace.data)
}

var builtWorkspace struct {
	once  sync.Once
	built bool
	data  []byte
}

// fixtureLaunch is a visit whose deadline is an hour away: tests set the placement's
// clock from it, but a helper's tries are timed by the real one, which a slow run must
// not see run out.
func fixtureLaunch(t *testing.T, data []byte) session.Launch {
	t.Helper()
	meta, err := checkpoint.Inspect(data, checkpoint.MaxRoom)
	if err != nil {
		t.Fatal(err)
	}
	return session.Launch{Harness: harness.NativeCodex, ExecutionID: uuid.NewString(), OperationID: uuid.NewString(), AllocationID: uuid.NewString(), Epoch: 1, Placement: localVolumeDriver, ThreadID: fixtureThread, InstructionDigest: fixtureConfig().InstructionDigest, Deadline: time.Now().UTC().Add(time.Hour), Allowances: map[string]session.Allowance{modelFixtureCapability: {Units: session.Limit{Bounded: true, Value: 100}, CostMicros: session.Limit{Bounded: true, Value: 1000}}}, CheckpointDigest: meta.SHA256}
}
func openFixture(t *testing.T, dir string, f *fakeDocker, a *fakeAuthority) *Placement {
	t.Helper()
	return openFixtureWith(t, dir, f, a, fixtureConfig())
}

func openFixtureWith(t *testing.T, dir string, f *fakeDocker, a *fakeAuthority, config PlacementConfig) *Placement {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := OpenPlacement(dir, &Engine{execute: f.run}, config, a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	f.now = func() time.Time { return p.now() }
	return p
}

func TestIgnoredSelectionBindsDockerVisitAndFixedCapture(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	l.IncludeIgnored = []string{"needed.bin", "cache/chosen.bin"}
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	changed := l
	changed.IncludeIgnored = []string{"other.bin"}
	if _, err = p.Prepare(t.Context(), changed, data); err == nil {
		t.Fatal("retained Docker operation accepted changed ignored selection")
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil {
		t.Fatal(err)
	}
	capture := ""
	for _, call := range f.calls {
		if strings.Contains(call, "/usr/local/bin/checkpoint capture ") {
			capture = call
		}
	}
	if !strings.HasSuffix(capture, "--include-ignored needed.bin --include-ignored cache/chosen.bin") {
		t.Fatalf("fixed helper did not receive selected ignored paths: %s", capture)
	}
	if strings.Join(stopped.Receipt.Launch.IncludeIgnored, ",") != "needed.bin,cache/chosen.bin" {
		t.Fatal("trusted stop receipt dropped selection")
	}
}

// The Docker stop runs the same helper's finish with a docker exec into a
// container whose main process the finish ends, so its acknowledgement can be
// lost the same way. The stop ignores that result: everything that proves it
// is recorded before, and it then stops the helper container itself. A lost
// finish therefore never leaves a Docker stop unproven. Guards: that the
// Docker placement keeps not depending on finish's exit status.
func TestDockerStopDoesNotDependOnFinishAcknowledgement(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	f.lostFinishAck = true
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	i, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, i); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(t.Context(), l, i)
	if err != nil || !stopped.ActualStopped || stopped.Receipt == nil || stopped.CheckpointDigest != l.CheckpointDigest {
		t.Fatalf("stop with a lost finish acknowledgement: %+v %v", stopped, err)
	}
	finished := false
	for _, call := range f.calls {
		finished = finished || strings.HasSuffix(call, checkpointCommandPath+" finish")
	}
	if !finished || len(f.containers) != 0 {
		t.Fatalf("finish ran %v; %d containers left", finished, len(f.containers))
	}
}

func TestPlacementDurablePrepareActivateStop(t *testing.T) {
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	a := &fakeAuthority{engine: f}
	dir := testutil.PrivateDir(t)
	p := openFixture(t, dir, f, a)
	inc, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if a.active {
		t.Fatal("preparation activated gateway")
	}
	again, err := p.Prepare(context.Background(), l, data)
	if err != nil || again != inc || f.next != 4 {
		t.Fatalf("prepare replay: %+v %v", again, err)
	}
	changed := l
	changed.Epoch++
	if _, err = p.Prepare(context.Background(), changed, data); err == nil {
		t.Fatal("changed intent adopted resources")
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	p = openFixture(t, dir, f, a)
	f.failActivationAck = true
	if err = p.Activate(context.Background(), l, inc); err == nil {
		t.Fatal("lost activation response hidden")
	}
	if err = p.Activate(context.Background(), l, inc); err != nil {
		t.Fatal(err)
	}
	if f.next != 4 || !a.active {
		t.Fatal("activation replay created replacement")
	}
	stopped, err := p.Stop(context.Background(), l, inc)
	if err != nil {
		t.Fatal(err)
	}
	if !stopped.ActualStopped || stopped.Receipt == nil || stopped.Receipt.Usage[modelFixtureCapability].Units != 17 || stopped.CheckpointDigest != l.CheckpointDigest {
		t.Fatalf("stopped receipt: %+v", stopped)
	}
	if !a.revoked || f.running(inc.ResourceUID) {
		t.Fatal("source authority or native writers remain")
	}
	if len(f.containers) != 0 || len(f.volumes) != 0 {
		t.Fatalf("stopped visit left resources: %d containers, %d volumes", len(f.containers), len(f.volumes))
	}
	before := a.seals
	_ = p.Close()
	p = openFixture(t, dir, f, a)
	replay, err := p.Stop(context.Background(), l, inc)
	if err != nil || replay.CheckpointDigest != stopped.CheckpointDigest || a.seals != before {
		t.Fatalf("immutable stop replay: %+v %v", replay, err)
	}
	if err = p.Activate(context.Background(), l, inc); err == nil {
		t.Fatal("stopped allocation reopened")
	}
}
func TestUnknownStopAndUsageNeverBecomeZero(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(context.Background(), l, inc); err != nil {
		t.Fatal(err)
	}
	a.sealFail = true
	stopped, err := p.Stop(context.Background(), l, inc)
	if !errors.Is(err, session.ErrUsageUnsealed) || !stopped.ActualStopped || stopped.Receipt != nil {
		t.Fatalf("unknown accounting: %+v %v", stopped, err)
	}
	a.sealFail = false
	stopped, err = p.Stop(context.Background(), l, inc)
	if err != nil || stopped.Receipt == nil {
		t.Fatalf("accounting recovery: %+v %v", stopped, err)
	}
}
func TestIncarnationQuotaAndOwnerChecks(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	a := &fakeAuthority{engine: f}
	dir := testutil.PrivateDir(t)
	p := openFixture(t, dir, f, a)
	inc, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = OpenPlacement(dir, &Engine{execute: f.run}, fixtureConfig(), a); err == nil {
		t.Fatal("second placement owner accepted")
	}
	wrong := inc
	wrong.ResourceUID = strings.Repeat("f", 64)
	if err = p.Activate(context.Background(), l, wrong); err == nil {
		t.Fatal("wrong incarnation activated")
	}
	for _, v := range f.volumes {
		v["CreatedAt"] = "replacement"
	}
	if err = p.Activate(context.Background(), l, inc); err == nil {
		t.Fatal("replaced quota volume adopted")
	}
}

// Changed placement settings are accepted until an execution record binds the
// earlier ones; afterwards the refusal names each changed setting.
func TestPlacementSettingsChangeOnlyWithoutExecutionRecords(t *testing.T) {
	t.Parallel()
	f := newFakeDocker()
	a := &fakeAuthority{engine: f}
	dir := testutil.PrivateDir(t)
	first := fixtureConfig()
	first.NativeImageID = "sha256:" + strings.Repeat("d", 64)
	p, err := OpenPlacement(dir, &Engine{execute: f.run}, first, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	p = openFixture(t, dir, f, a)
	data := fixtureArtifact(t)
	if _, err = p.Prepare(context.Background(), fixtureLaunch(t, data), data); err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	changed := fixtureConfig()
	changed.GatewayPort = 8845
	_, err = OpenPlacement(dir, &Engine{execute: f.run}, changed, a)
	resolved, _ := filepath.EvalSymlinks(dir)
	want := "local placement settings changed (local.gatewayPort 8844 -> 8845), but 1 execution record in " +
		resolved + " was prepared under the earlier values; set them back, or remove those sessions first " +
		"(\"sproozi cancel\" a running one, then \"sproozi rm\")"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	// A removed record no longer blocks a settings change.
	records, _ := filepath.Glob(filepath.Join(resolved, "*.json"))
	for _, record := range records {
		if filepath.Base(record) == placementConfigFile {
			continue
		}
		var fields map[string]any
		raw, err := os.ReadFile(record)
		if err != nil || json.Unmarshal(raw, &fields) != nil {
			t.Fatalf("read record %s: %v", record, err)
		}
		fields["removed"] = true
		if raw, err = json.Marshal(fields); err != nil {
			t.Fatal(err)
		}
		if err = testutil.WriteFile(record, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if p, err = OpenPlacement(dir, &Engine{execute: f.run}, changed, a); err != nil {
		t.Fatalf("removed record still blocks: %v", err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	var nilPlacement *Placement
	if err = nilPlacement.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitialNativeGateRejectionCanAbortWithoutActivationOrCheckpoint(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	l.ThreadID, l.CheckpointDigest = "", ""
	f := newFakeDocker()
	f.rejectNativeActivation, f.failCapture = true, true
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(t.Context(), l, freshWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, inc); err == nil {
		t.Fatal("native version gate failure hidden")
	}
	o, err := p.Abort(t.Context(), l, inc)
	if err != nil || o.State != session.PlacementStopped || o.Stopped == nil || !o.Stopped.ActualStopped {
		t.Fatalf("rejected activation abort: %+v %v", o, err)
	}
	if !a.revoked || a.active || a.activate != 1 || a.bound || o.Launch.ThreadID != "" ||
		o.Stopped.CheckpointDigest != "" || len(o.Stopped.Checkpoint) != 0 || o.Stopped.Receipt == nil {
		t.Fatal("abort reopened authority, fabricated native identity or required a checkpoint")
	}
	for _, container := range f.containers {
		if container.State.Running || container.State.Pid != 0 {
			t.Fatal("abort left an execution writer running")
		}
	}
	seals := a.seals
	if _, err = p.Abort(t.Context(), l, inc); err != nil || a.seals != seals {
		t.Fatalf("abort replay replaced sealed receipt: %v", err)
	}
	if err = p.Activate(t.Context(), l, inc); err == nil || a.activate != 1 {
		t.Fatal("aborted initial allocation reopened")
	}
}

func TestFirstLocalSessionBindsGeneratedNativeUUID(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	l.ThreadID = ""
	l.CheckpointDigest = ""
	f := newFakeDocker()
	f.capture = data
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(context.Background(), l, freshWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(context.Background(), l, inc); err != nil {
		t.Fatal(err)
	}
	stopped, err := p.Stop(context.Background(), l, inc)
	if err != nil {
		t.Fatal(err)
	}
	if !a.bound || stopped.ThreadID != fixtureThread || stopped.Receipt == nil {
		t.Fatalf("first local binding: %+v", stopped)
	}
	if !session.SameLaunch(stopped.Launch, l) || !session.SameLaunch(stopped.Receipt.Launch, l) {
		t.Fatalf("binding rewrote the immutable launch: %+v", stopped.Launch)
	}
	replay, err := p.Stop(context.Background(), l, inc)
	if err != nil || replay.CheckpointDigest != stopped.CheckpointDigest || replay.ThreadID != fixtureThread {
		t.Fatalf("launch replay: %+v %v", replay, err)
	}
	rewritten := l
	rewritten.ThreadID = fixtureThread
	if _, err = p.Stop(context.Background(), rewritten, inc); err == nil {
		t.Fatal("a launch rewritten with the bound thread replayed the stop")
	}
}

// A person who moved to another conversation, as with /clear, is kept there:
// the stop of a resumed visit names the thread its own supervisor reported,
// binds none with the gateway owner, and accepts only a checkpoint of it.
func TestStopOfAResumedVisitKeepsTheConversationItMovedTo(t *testing.T) {
	t.Parallel()
	const moved = "87654321-4321-4321-4321-cba987654321"
	for name, thread := range map[string]string{"checkpoint of that conversation": moved, "checkpoint of the launch's": fixtureThread} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data := fixtureArtifact(t)
			l := fixtureLaunch(t, data)
			f := newFakeDocker()
			f.moved, f.capture = moved, buildFixtureArtifact(t, thread)
			a := &fakeAuthority{engine: f}
			p := openFixture(t, testutil.PrivateDir(t), f, a)
			inc, err := p.Prepare(t.Context(), l, data)
			if err != nil {
				t.Fatal(err)
			}
			if err = p.Activate(t.Context(), l, inc); err != nil {
				t.Fatal(err)
			}
			stopped, err := p.Stop(t.Context(), l, inc)
			if thread != moved {
				if err == nil && len(stopped.Checkpoint) != 0 {
					t.Fatalf("a checkpoint of another conversation was kept: %+v", stopped.ThreadID)
				}
				return
			}
			if err != nil || stopped.ThreadID != moved || len(stopped.Checkpoint) == 0 || a.bound ||
				!session.SameLaunch(stopped.Launch, l) {
				t.Fatalf("stop: thread %s, bound %v, %v", stopped.ThreadID, a.bound, err)
			}
			replay, err := p.Stop(t.Context(), l, inc)
			if err != nil || replay.ThreadID != moved || replay.CheckpointDigest != stopped.CheckpointDigest {
				t.Fatalf("replay: thread %s, %v", replay.ThreadID, err)
			}
		})
	}
}

// An open dialog is reported while the visit runs, and not once it stopped.
func TestOpenDialogAsksOnlyAnActiveVisit(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	p := openFixture(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f})
	inc, err := p.Prepare(t.Context(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, inc); err != nil {
		t.Fatal(err)
	}
	asks := func(want string) {
		t.Helper()
		if waiting, err := p.OpenDialog(t.Context(), l, inc); err != nil || waiting != want {
			t.Fatalf("open dialog: %q %v, want %q", waiting, err, want)
		}
		if omitted, err := p.LeavesOut(t.Context(), l, inc); err != nil || (omitted != nil) != (want != "") {
			t.Fatalf("leaves out %+v, %v", omitted, err)
		}
	}
	asks("")
	f.dialog = "an open dialog to be closed"
	asks(f.dialog)
	f.dialog = ""
	if _, err = p.Stop(t.Context(), l, inc); err != nil {
		t.Fatal(err)
	}
	f.dialog = "an open dialog to be closed"
	asks("")
}

// A first visit whose supervisor reports it turnless stops promptly: usage is
// sealed without a bound thread and only its files are captured. These can't
// be, so the visit says that they are lost.
func TestTurnlessFirstVisitStopsWithoutThreadOrCheckpoint(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	l.ThreadID, l.CheckpointDigest = "", ""
	l.HarnessArgs = []string{"--search"}
	f := newFakeDocker()
	f.turnless, f.captureExit = true, checkpoint.ExitStateRefused
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(t.Context(), l, freshWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(t.Context(), l, inc); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.containers {
		if c.configured == nil {
			continue
		}
		var launch harness.NativeLaunch
		if err = json.Unmarshal(c.configured, &launch); err != nil || !slices.Equal(launch.Args, l.HarnessArgs) {
			t.Fatalf("native launch args = %q %v", launch.Args, err)
		}
	}
	stopped, err := p.Stop(t.Context(), l, inc)
	if err != nil {
		t.Fatal(err)
	}
	if a.bound || stopped.ThreadID != "" || stopped.Receipt == nil || len(stopped.Checkpoint) != 0 ||
		stopped.CheckpointDigest != "" || !stopped.ActualStopped {
		t.Fatalf("turnless stop: %+v", stopped)
	}
	if !stopped.Exit.Stopped() || stopped.Exit.Lost != session.LostAll {
		t.Fatalf("turnless stop says %+v of the files it could not save", stopped.Exit)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "/checkpoint capture ") && strings.Contains(call, "--thread") {
			t.Fatalf("turnless stop captured a conversation: %s", call)
		}
	}
	if replay, err := p.Stop(t.Context(), l, inc); err != nil || replay.Receipt == nil || replay.ThreadID != "" {
		t.Fatalf("turnless stop replay: %+v %v", replay, err)
	}
}

func TestCaptureFailureKeepsActualStopAndBlocksActivation(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	f.failCapture = true
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(context.Background(), l, inc); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Stop(context.Background(), l, inc); err == nil {
		t.Fatal("failed capture became checkpoint")
	}
	o, err := p.Inspect(context.Background(), l)
	if err != nil || o.State != session.PlacementStopped || !o.Stopped.ActualStopped || len(o.Stopped.Checkpoint) != 0 {
		t.Fatalf("retained actual fence: %+v %v", o, err)
	}
	if err = p.Activate(context.Background(), l, inc); err == nil {
		t.Fatal("capture failure reopened source")
	}
	f.failCapture = false
	if stopped, err := p.Stop(context.Background(), l, inc); err != nil || len(stopped.Checkpoint) == 0 {
		t.Fatalf("capture recovery: %+v %v", stopped, err)
	}
}

func TestNativeAcknowledgementIsNotAWriterFence(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	f.capture = data
	a := &fakeAuthority{engine: f}
	p := openFixture(t, testutil.PrivateDir(t), f, a)
	inc, err := p.Prepare(context.Background(), l, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Activate(context.Background(), l, inc); err != nil {
		t.Fatal(err)
	}
	f.quiesceAcknowledgesOnly = true
	f.failStop = true
	if _, err = p.Stop(context.Background(), l, inc); err == nil {
		t.Fatal("native stop reply accepted without engine fence")
	}
	if a.seals != 0 || !f.containers[inc.ResourceUID].State.Running {
		t.Fatal("usage settled before independent actual stop")
	}
	f.failStop = false
	stopped, err := p.Stop(context.Background(), l, inc)
	if err != nil || !stopped.ActualStopped || stopped.Receipt == nil {
		t.Fatalf("actual fence recovery: %+v %v", stopped, err)
	}
}

// A task is a fresh launch's first prompt: it reaches the native contract,
// with no conversation to resume, beside the observer's own bound.
func TestPreparedNativeLaunchCarriesTaskAndIndependentRolloutLimit(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	engine := newFakeDocker()
	p := openFixture(t, testutil.PrivateDir(t), engine, &fakeAuthority{engine: engine})
	launch := fixtureLaunch(t, data)
	launch.ThreadID, launch.CheckpointDigest = "", ""
	launch.Task = "Inspect the workspace and report the result."
	if _, err := p.Prepare(context.Background(), launch, freshWorkspace(t)); err != nil {
		t.Fatal(err)
	}
	var configured harness.NativeLaunch
	for _, container := range engine.containers {
		if len(container.configured) > 0 {
			if err := json.Unmarshal(container.configured, &configured); err != nil {
				t.Fatal(err)
			}
		}
	}
	if configured.Task != launch.Task || configured.ThreadID != "" || configured.RolloutMaxBytes != 64<<20 || configured.RolloutMaxBytes == p.config.MaxCheckpointBytes {
		t.Fatalf("native task/thread/observer bound lost: %+v", configured)
	}
}

func writeProfileFixture(t *testing.T, folder, skill, instructions string) {
	t.Helper()
	path := filepath.Join(folder, "skills", skill, "SKILL.md")
	// Profile folders must be private to their owner, as they are on Windows.
	if err := testutil.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteFile(path, []byte("---\nname: "+skill+"\ndescription: Fixture skill\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteFile(filepath.Join(folder, "AGENTS.md"), []byte(instructions), 0600); err != nil {
		t.Fatal(err)
	}
}

// The profile travels in the launch configuration, so the agent container
// keeps its workspace-only mount contract on every host platform.
func TestLaunchConfigurationCarriesTheProfileAsItIsNow(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	a := &fakeAuthority{engine: f}
	config := fixtureConfig()
	config.ProfileDirectory = filepath.Join(testutil.PrivateDir(t), "profile")
	writeProfileFixture(t, config.ProfileDirectory, "review", "Profile instructions")
	p := openFixtureWith(t, testutil.PrivateDir(t), f, a, config)
	if _, err := p.Prepare(context.Background(), l, data); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range f.containers {
		if len(c.Mounts) > 1 {
			t.Fatalf("container %s gained a mount: %+v", c.Name, c.Mounts)
		}
		if len(c.configured) == 0 {
			continue
		}
		var launch harness.NativeLaunch
		if err := json.Unmarshal(c.configured, &launch); err != nil {
			t.Fatal(err)
		}
		profile, err := agentprofile.FromArchive(launch.ProfileArchive)
		if err != nil || profile.Instructions != "Profile instructions" || len(profile.Skills) != 1 {
			t.Fatalf("configured profile=%+v err=%v", profile, err)
		}
		found = true
	}
	if !found {
		t.Fatal("agent was not configured")
	}
}

func TestInvalidProfileStopsPreparation(t *testing.T) {
	t.Parallel()
	data := fixtureArtifact(t)
	l := fixtureLaunch(t, data)
	f := newFakeDocker()
	config := fixtureConfig()
	config.ProfileDirectory = filepath.Join(testutil.PrivateDir(t), "profile")
	writeProfileFixture(t, config.ProfileDirectory, "sproozi-access", "Profile instructions")
	p := openFixtureWith(t, testutil.PrivateDir(t), f, &fakeAuthority{engine: f}, config)
	if _, err := p.Prepare(context.Background(), l, data); err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("prepare with reserved profile skill = %v", err)
	}
}
