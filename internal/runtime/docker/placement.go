package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

const (
	roleAgent             = "agent"
	roleHelper            = "helper"
	roleAnchor            = "anchor"
	nativeCommandPath     = "/usr/local/bin/native-session"
	checkpointCommandPath = "/usr/local/bin/checkpoint"
	networkCommandPath    = "/usr/local/bin/sproozi-network"
	launchLabel           = "sproozi.com/launch"
	nativeUser            = "1000:1000"
)

var (
	_ session.Placement      = (*Placement)(nil)
	_ session.DialogObserver = (*Placement)(nil)
)
var _ session.TerminalPlacement = (*Placement)(nil)
var _ session.PreparationAborter = (*Placement)(nil)

type NativeAccess struct {
	TrustBundlePEM []byte
	Env            []string
	Model          string
	Options        []string
	ClientConfig   *harness.NativeClientConfig
}

// Remote switches the active visit's remote control on or off. The gateway
// serves the vendor's requests before the harness is asked to connect, and
// refuses them shortly after it was asked to disconnect, whether or not it did.
// Like an attachment it holds no lock while it waits for the sandbox, so a
// stop, a cancellation and the deadline go through meanwhile.
func (p *Placement) Remote(ctx context.Context, l session.Launch, i session.Incarnation, on bool) (harness.RemoteStatus, error) {
	gate := func(ctx context.Context, on bool) error { return p.authority.SetRemote(ctx, l, i, on) }
	r, reason, err := p.openRemote(ctx, l, i, on)
	if err != nil {
		return harness.RemoteStatus{}, err
	}
	if reason != "" {
		return harness.RemoteUnoffered(reason), harness.CloseRemote(ctx, gate)
	}
	control := func(ctx context.Context, op harness.NativeOp) ([]byte, error) {
		if err := p.verify(ctx, r); err != nil {
			return nil, err
		}
		return p.engine.NativeOperation(ctx, *r.Agent, op, nil)
	}
	return harness.SwitchRemote(ctx, l.Harness, on, gate, control)
}

// openRemote finds the active visit and, to switch remote control on, opens
// the gateway. It does both under the visit's lock, so the gateway never opens
// for a visit whose stop has begun.
func (p *Placement) openRemote(ctx context.Context, l session.Launch, i session.Incarnation, on bool) (placementRecord, harness.RemoteReason, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return placementRecord{}, "", err
	}
	defer unlock()
	r, err := p.bound(l, i)
	if err != nil {
		return r, "", err
	}
	if err = r.admit(evRemote, p.now()); err != nil {
		return r, "", fmt.Errorf("docker remote control is not active: %w", err)
	}
	reason := harness.UnofferedRemote(l.Harness, p.login(r.Launch) != nil, l.Task, l.RemoteName)
	if on && reason == "" {
		err = p.authority.SetRemote(ctx, l, i, true)
	}
	return r, reason, err
}

// ErrGrantMissing is what an Authority returns when the visit has no grant:
// its preparation stopped before InitializeAllocation recorded one.
var ErrGrantMissing = errors.New("docker gateway: allocation record missing")

// Authority is the trusted home gateway/accounting owner. It persists exact
// allocation/container bindings; native diagnostics and checkpoint bytes never
// initialize, activate, revoke or settle their own authority.
type Authority interface {
	InitializeAllocation(context.Context, session.Launch, session.Incarnation) (NativeAccess, error)
	Activate(context.Context, session.Launch, session.Incarnation) error
	Revoke(context.Context, session.Launch, session.Incarnation) error
	Seal(context.Context, session.Launch, session.Incarnation) (map[string]budget.TrustedUsage, error)
	BindNative(context.Context, session.Launch, session.Incarnation, string) error
	// SetRemote makes the gateway serve, or refuse again, the vendor's
	// remote-control requests for the active visit (ADR 0098).
	SetRemote(context.Context, session.Launch, session.Incarnation, bool) error
}
type ResourceLimits struct{ MemoryBytes, CPUMilli, PIDs int64 }
type PlacementConfig struct {
	Harness                                        harness.NativeKind
	Name                                           string
	NativeImageID, HelperImageID, AnchorImageID    string
	NetworkName, GatewayIPv4                       string
	GatewayPort                                    uint16
	Instructions                                   string
	InstructionDigest                              string
	AgentLimits, HelperLimits, AnchorLimits        ResourceLimits
	VolumeBytes, MaxCheckpointBytes, RetainedBytes int64
	// SignIn mounts the harness's own persistent sign-in file into every
	// agent, because the gateway forwards that credential (ADR 0047). The
	// login store is ADR 0049's.
	SignIn bool
	// ProfileDirectory is the user's profile folder, set by the home from the
	// configuration file's location, never from its contents. Each launch
	// sends the profile as it is then.
	ProfileDirectory string `json:"-"`
}

func (c PlacementConfig) validate() error {
	if c.Harness.Validate() != nil {
		return errors.New("docker placement requires an explicit supported native harness")
	}
	if c.NetworkName == "host" || c.NetworkName == "none" {
		return errors.New("docker anchor requires a bridge network")
	}
	ip, err := netip.ParseAddr(c.GatewayIPv4)
	if !resourceName.MatchString(c.Name) || !resourceName.MatchString(c.NetworkName) || err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || c.GatewayPort == 0 || c.Instructions == "" || fmt.Sprintf("%x", sha256.Sum256([]byte(c.Instructions))) != c.InstructionDigest || c.VolumeBytes < 16<<20 || c.VolumeBytes > 4<<30 || c.MaxCheckpointBytes <= 0 || c.MaxCheckpointBytes > 64<<20 || c.RetainedBytes < c.MaxCheckpointBytes*2 {
		return errors.New("invalid Docker placement configuration")
	}
	if err := c.validateHarnessFiles(); err != nil {
		return err
	}
	for _, image := range []string{c.NativeImageID, c.HelperImageID, c.AnchorImageID} {
		if !strings.HasPrefix(image, "sha256:") || !objectID.MatchString(strings.TrimPrefix(image, "sha256:")) {
			return errors.New("docker placement requires pinned images")
		}
	}
	for _, limit := range []ResourceLimits{c.AgentLimits, c.HelperLimits, c.AnchorLimits} {
		if limit.MemoryBytes < 16<<20 || limit.MemoryBytes > 16<<30 || limit.CPUMilli < 1 || limit.CPUMilli > 16000 || limit.PIDs < 1 || limit.PIDs > 1024 {
			return errors.New("invalid Docker placement resource limits")
		}
	}
	return nil
}

// validateHarnessFiles checks the settings that place the user's own files:
// the harness's sign-in and the profile folder.
func (c PlacementConfig) validateHarnessFiles() error {
	if h, _ := harness.Managed(c.Harness); c.SignIn && h.SignInFile == "" {
		return fmt.Errorf("%s has no sign-in file to keep; configure a provider key for it", c.Harness)
	}
	if c.ProfileDirectory != "" && !filepath.IsAbs(c.ProfileDirectory) {
		return errors.New("docker placement profile folder must be absolute")
	}
	return nil
}

func validUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s && u != uuid.Nil
}

// validateLaunch checks a launch against this placement. A first visit from a
// Git workspace names neither a native thread nor a checkpoint.
func (p *Placement) validateLaunch(l session.Launch) error {
	initial := l.CheckpointDigest == ""
	if err := workspace.ValidateIgnoredPaths(l.IncludeIgnored); err != nil {
		return err
	}
	if l.Harness != p.config.Harness || !validUUID(l.ExecutionID) || !validUUID(l.OperationID) || !validUUID(l.AllocationID) || l.Epoch == 0 || l.Placement != p.config.Name || l.InstructionDigest != p.config.InstructionDigest || len(l.Allowances) == 0 || len(l.Allowances) > 32 {
		return errors.New("invalid Docker launch binding")
	}
	if (!initial && !validUUID(l.ThreadID)) || (initial && l.ThreadID != "") {
		return errors.New("invalid initial/resume native identity")
	}
	for name, a := range l.Allowances {
		if !resourceName.MatchString(name) || !a.Units.Valid() || !a.CostMicros.Valid() {
			return errors.New("invalid or exhausted Docker allowance")
		}
	}
	return nil
}

// Prepare restores a checkpoint, or for a first visit a captured Git workspace,
// into a fresh inert container. A first visit has no fabricated native UUID:
// the graceful stop binds the genuine one once, without changing the launch.
func (p *Placement) Prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Incarnation{}, err
	}
	defer unlock()
	if err := p.validateLaunch(l); err != nil {
		return session.Incarnation{}, err
	}
	if l.CheckpointDigest == "" {
		if int64(len(data)) > p.config.MaxCheckpointBytes {
			return session.Incarnation{}, errors.New("invalid initial workspace artifact")
		}
	} else {
		if size, limit := len(data), p.config.MaxCheckpointBytes; int64(size) > limit {
			// As one that comes back from a cluster with a higher limit.
			return session.Incarnation{}, &session.StartRefused{Reason: fmt.Sprintf("the session holds %.1f MiB, but "+
				"local.maxCheckpointBytes lets this machine run at most %.1f MiB; raise it in config.json, then run sproozi "+
				"service stop --leave-running and sproozi service start", float64(size)/(1<<20), float64(limit)/(1<<20))}
		}
		meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
		if err != nil {
			return session.Incarnation{}, err
		}
		if meta.Harness != l.Harness || meta.ThreadID != l.ThreadID || meta.SHA256 != l.CheckpointDigest {
			return session.Incarnation{}, errors.New("docker checkpoint identity mismatch")
		}
	}
	return p.prepare(ctx, l, data)
}
func (p *Placement) prepare(ctx context.Context, l session.Launch, data []byte) (session.Incarnation, error) {
	l.Deadline = l.Deadline.UTC()
	l.IncludeIgnored = append([]string(nil), l.IncludeIgnored...)
	r, err := p.load(l)
	if os.IsNotExist(err) {
		r = placementRecord{Version: recordVersion, ConfigDigest: p.digest, Launch: l, Execution: "spz-" + operationKey(l)[:32], InputDigest: fmt.Sprintf("%x", sha256.Sum256(data))}
		if err = r.admit(evCreate, p.now()); err != nil {
			return session.Incarnation{}, err
		}
		if err = p.retain(operationKey(l)+".input", data, false); err != nil {
			return session.Incarnation{}, err
		}
		if err = p.commit(&r, evCreate); err != nil {
			return session.Incarnation{}, err
		}
	} else if err != nil {
		return session.Incarnation{}, err
	}
	if r.InputDigest != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return session.Incarnation{}, errors.New("docker prepare input changed")
	}
	if r.Phase == phasePrepared {
		// The preparation already happened: replay its incarnation.
		return p.incarnation(r)
	}
	if err = r.admit(evPrepared, p.now()); err != nil {
		return session.Incarnation{}, err
	}
	if err = p.drivePrepare(ctx, &r, data); err != nil {
		return session.Incarnation{}, err
	}
	return p.incarnation(r)
}
func (p *Placement) spec(r placementRecord, role string) ManagedSpec {
	limits, image, network := p.config.AgentLimits, p.config.NativeImageID, ""
	switch role {
	case roleAnchor:
		limits, image, network = p.config.AnchorLimits, p.config.AnchorImageID, p.config.NetworkName
	case roleHelper:
		limits, image, network = p.config.HelperLimits, p.config.HelperImageID, "none"
	case roleAgent:
		if r.Anchor != nil {
			network = "container:" + r.Anchor.ID
		}
	}
	spec := ManagedSpec{Name: r.name(role), Execution: r.Launch.AllocationID, Role: role, ImageID: image, NetworkMode: network, MemoryBytes: limits.MemoryBytes, CPUMilli: limits.CPUMilli, PIDs: limits.PIDs, Deadline: deadline.At(r.Launch.Deadline).String(), SaveBy: session.SaveBy(r.Launch.Deadline, r.Launch.Task).String(), GatewayIPv4: p.config.GatewayIPv4, GatewayPort: p.config.GatewayPort}
	encoded, _ := json.Marshal(r.Launch)
	spec.IntentDigest = fmt.Sprintf("%x", sha256.Sum256(append(encoded, []byte(r.ConfigDigest+r.InputDigest)...)))
	if role == roleAnchor {
		spec.Hostname = harness.RemoteHostname(p.config.Harness, r.Launch.RemoteName)
	} else {
		spec.Volume = r.Volume
	}
	if role == roleAgent {
		spec.Login = p.login(r.Launch)
	}
	return spec
}

// login is the launch's login store, or nil when the gateway holds the
// provider credential: one volume per installation, harness placement and
// login name (ADR 0049). The installation's own network name keeps two
// installations on one engine from sharing a sign-in.
func (p *Placement) login(l session.Launch) *LoginMount {
	h, err := harness.Managed(p.config.Harness)
	if !p.config.SignIn || err != nil || h.SignInFile == "" {
		return nil
	}
	return &LoginMount{Volume: LoginVolume(p.config.NetworkName, p.config.Name, l.Login), File: h.SignInFile}
}

// LoginVolume names a login's volume.
func LoginVolume(network, placement, login string) string {
	return network + "-" + placement + "-login-" + harness.LoginOrDefault(login)
}
func (p *Placement) resource(ctx context.Context, r *placementRecord, role string, target **Instance) error {
	spec := p.spec(*r, role)
	if *target == nil {
		i, err := p.engine.EnsureManaged(ctx, spec)
		if err != nil {
			return err
		}
		*target = &i
		if err = p.save(*r); err != nil {
			return err
		}
	} else if err := p.engine.VerifyManaged(ctx, **target, spec); err != nil {
		return err
	}
	return p.engine.Start(ctx, **target)
}

// drivePrepare creates and configures a creating visit's containers. The
// caller has admitted evPrepared.
func (p *Placement) drivePrepare(ctx context.Context, r *placementRecord, data []byte) error {
	if r.Volume == nil {
		v, err := p.engine.EnsureVolume(ctx, r.Execution+"-workspace", r.Launch.AllocationID, p.config.VolumeBytes)
		if err != nil {
			return err
		}
		r.Volume = &v
		if err = p.save(*r); err != nil {
			return err
		}
	}
	if err := p.resource(ctx, r, roleAnchor, &r.Anchor); err != nil {
		return err
	}
	if err := p.resource(ctx, r, roleHelper, &r.Helper); err != nil {
		return err
	}
	if err := p.engine.PrepareArtifact(ctx, *r.Helper, p.config.Harness, data, p.config.MaxCheckpointBytes, p.config.InstructionDigest, r.fresh()); err != nil {
		if olderHelper(err) && strings.Contains(err.Error(), "json: unknown field") {
			// This version could read it, or Prepare would have refused it.
			return &session.StartRefused{Reason: "its saved conversation needs this release's agent image, and this machine " +
				"still has an earlier one; run sproozi images prepare first"}
		}
		return err
	}
	if login := p.login(r.Launch); login != nil {
		if err := p.engine.EnsureLoginVolume(ctx, *login, p.config.Harness, p.config.HelperImageID); err != nil {
			return fmt.Errorf("docker login volume: %w", err)
		}
	}
	if err := p.resource(ctx, r, roleAgent, &r.Agent); err != nil {
		return err
	}
	inc, err := p.incarnation(*r)
	if err != nil {
		return err
	}
	access, err := p.authority.InitializeAllocation(ctx, r.Launch, inc)
	if err != nil {
		return err
	}
	// The profile travels with the launch configuration rather than a host
	// mount, so every platform delivers it the same way and the container
	// keeps its workspace-only mount contract.
	profile, _, err := agentprofile.ArchiveDirectory(p.config.ProfileDirectory)
	if err != nil {
		return fmt.Errorf("profile: %w", err)
	}
	signIn := ""
	if p.login(r.Launch) != nil {
		signIn = api.SignInDirectory
	}
	contract := harness.NativeLaunch{SignInDirectory: signIn, Harness: p.config.Harness, Deadline: r.Launch.Deadline, ThreadID: r.Launch.ThreadID, Task: r.Launch.Task, Instructions: p.config.Instructions, InstructionDigest: p.config.InstructionDigest, Env: access.Env, Model: access.Model, Options: access.Options, Args: r.Launch.HarnessArgs, ClientConfig: access.ClientConfig, TrustBundlePEM: access.TrustBundlePEM, RolloutMaxBytes: harness.NativeRolloutMaxBytes, ProfileArchive: profile}
	contract.OfferRemote(r.Launch.RemoteName)
	if err := contract.Validate(p.now()); err != nil {
		return err
	}
	output, err := p.configure(ctx, *r.Agent, contract)
	if err != nil {
		return err
	}
	if _, err = harness.DecodeNativeReply(output, harness.NativeConfigure, harness.NativePrepared, contract.ThreadID); err != nil {
		return err
	}
	return p.commit(r, evPrepared)
}

// configure sends the agent its launch. An image from before remote control
// refuses a launch that has a name for it, before it does anything, so the
// launch then goes without: the session runs, and Remote says which image it
// needs (RemoteReasonImage).
func (p *Placement) configure(ctx context.Context, agent Instance, contract harness.NativeLaunch) ([]byte, error) {
	input, err := json.Marshal(contract)
	if err != nil {
		return nil, err
	}
	output, err := p.engine.NativeOperation(ctx, agent, harness.NativeConfigure, input)
	if err == nil || contract.RemoteName == "" || !strings.Contains(err.Error(), `unknown field "remoteName"`) {
		return output, err
	}
	contract.RemoteName = ""
	return p.configure(ctx, agent, contract)
}

func (p *Placement) incarnation(r placementRecord) (session.Incarnation, error) {
	return r.incarnation()
}

// incarnation is the visit's native incarnation: its exact agent container.
func (r placementRecord) incarnation() (session.Incarnation, error) {
	if r.Agent == nil || !objectID.MatchString(r.Agent.ID) || r.Agent.Execution != r.Launch.AllocationID {
		return session.Incarnation{}, errors.New("docker native incarnation unavailable")
	}
	return session.Incarnation{ExecutionID: r.Launch.AllocationID, ResourceUID: r.Agent.ID}, nil
}
func (p *Placement) bound(l session.Launch, i session.Incarnation) (placementRecord, error) {
	r, err := p.load(l)
	if err != nil {
		return r, err
	}
	actual, err := p.incarnation(r)
	if err != nil || actual != i {
		return r, errors.New("docker execution incarnation mismatch")
	}
	return r, nil
}
func (p *Placement) verify(ctx context.Context, r placementRecord) error {
	if r.Agent == nil || r.Anchor == nil || r.Helper == nil || r.Volume == nil {
		return errors.New("docker execution registration incomplete")
	}
	for _, role := range []string{roleAnchor, roleHelper, roleAgent} {
		i := r.Agent
		switch role {
		case roleAnchor:
			i = r.Anchor
		case roleHelper:
			i = r.Helper
		}
		if err := p.engine.VerifyManaged(ctx, *i, p.spec(r, role)); err != nil {
			return err
		}
	}
	anchor, err := p.engine.Observe(ctx, *r.Anchor)
	if err != nil || !anchor.Running || anchor.PID <= 0 {
		return errors.New("docker network anchor unavailable")
	}
	return p.engine.CheckAnchor(ctx, *r.Anchor, p.config.GatewayIPv4, p.config.GatewayPort)
}
func (p *Placement) Activate(ctx context.Context, l session.Launch, i session.Incarnation) error {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := p.bound(l, i)
	if err != nil {
		return err
	}
	return p.activate(ctx, &r, i)
}

// activate retries only the exact retained intent. The same trusted authority
// and fixed native launch gate are revalidated before recording activation.
// An active visit already holds the outcome, so it replays without repeating
// the side effects or consulting the deadline (ADR 0058).
func (p *Placement) activate(ctx context.Context, r *placementRecord, i session.Incarnation) error {
	if r.Phase == phaseActive {
		return nil
	}
	if err := r.admit(evActivate, p.now()); err != nil {
		return err
	}
	if err := p.verify(ctx, *r); err != nil {
		return err
	}
	if err := p.commit(r, evActivate); err != nil {
		return err
	}
	if err := p.authority.Activate(ctx, r.Launch, i); err != nil {
		return err
	}
	output, err := p.engine.NativeOperation(ctx, *r.Agent, harness.NativeActivate, nil)
	if err != nil {
		return err
	}
	if _, err = harness.DecodeInitialNativeReply(output, harness.NativeActivate, harness.NativeActive, r.Launch.ThreadID); err != nil {
		return err
	}
	return p.commit(r, evActivated)
}

func (p *Placement) Inspect(ctx context.Context, l session.Launch) (session.Observation, error) {
	o := session.Observation{Launch: l, State: session.PlacementUnknown}
	unlock, err := p.lockOperation(l)
	if err != nil {
		return o, err
	}
	defer unlock()
	r, err := p.load(l)
	if os.IsNotExist(err) {
		o.State = session.PlacementAbsent
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if r.Phase == phaseCreating {
		o.State = session.PlacementPreparing
		if r.Agent != nil {
			o.Incarnation, err = p.incarnation(r)
		}
		return o, err
	}
	inc, err := p.incarnation(r)
	if err != nil {
		return o, err
	}
	o.Launch, o.Incarnation = r.Launch, inc
	if r.Phase == phaseActivating {
		// An activation interrupted after its record was saved is completed
		// from the same retained intent rather than reported as prepared.
		if err = p.activate(ctx, &r, inc); err != nil {
			return o, err
		}
	}
	if r.ActualStopped {
		stopped, err := p.stopped(r)
		if err != nil {
			return o, err
		}
		o.State, o.Stopped = session.PlacementStopped, &stopped
		return o, nil
	}
	if err = p.verify(ctx, r); err != nil {
		return o, err
	}
	state, err := p.engine.Observe(ctx, *r.Agent)
	if err != nil {
		return o, err
	}
	if !state.Running || state.PID <= 0 {
		return o, errors.New("docker native execution ended without retained stop")
	}
	switch r.Phase {
	case phasePrepared:
		o.State = session.PlacementPrepared
	case phaseActive:
		o.State = session.PlacementActive
	}
	return o, nil
}

// Fenced reports, without changing any resource, whether this placement
// independently recorded that the launch's containers stopped or never
// existed. It is evidence that the allocation no longer consumes trust.
func (p *Placement) Fenced(l session.Launch) (bool, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return false, err
	}
	defer unlock()
	r, err := p.load(l)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return r.ActualStopped || r.Removed, nil
}
func (p *Placement) stopped(r placementRecord) (session.Stopped, error) {
	inc, err := p.incarnation(r)
	if err != nil {
		return session.Stopped{}, err
	}
	stopped := session.Stopped{Launch: r.Launch, Incarnation: inc, ActualStopped: r.ActualStopped, ThreadID: r.thread(), Receipt: r.Receipt, CheckpointDigest: r.CheckpointDigest, Exit: r.Exited}
	if r.CheckpointDigest != "" {
		data, err := p.read("out-"+r.CheckpointDigest+".checkpoint", p.config.MaxCheckpointBytes)
		if err != nil {
			return stopped, err
		}
		meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
		if err != nil || meta.SHA256 != r.CheckpointDigest || meta.Harness != r.Launch.Harness || meta.ThreadID != r.thread() {
			return stopped, errors.New("retained Docker checkpoint changed")
		}
		stopped.Checkpoint = data
	}
	if r.FilesDigest != "" {
		if stopped.Workspace, err = p.read("out-"+r.FilesDigest+".workspace", p.config.MaxCheckpointBytes); err != nil {
			return stopped, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(stopped.Workspace)) != r.FilesDigest {
			return stopped, errors.New("retained Docker workspace changed")
		}
	}
	return stopped, nil
}
func (p *Placement) Stop(ctx context.Context, l session.Launch, i session.Incarnation) (session.Stopped, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return session.Stopped{}, err
	}
	defer unlock()
	r, err := p.bound(l, i)
	if err != nil {
		return session.Stopped{}, err
	}
	// An aborting or aborted visit has no new move checkpoint, and a
	// preparation is cancelled rather than stopped.
	if r.Phase == phaseStopped {
		// The stop is durable; removal failure is retried by the next call.
		_ = p.release(ctx, &r)
		return p.stopped(r)
	}
	if err = r.admit(evStop, p.now()); err != nil {
		return session.Stopped{}, err
	}
	if err = p.commit(&r, evStop); err != nil {
		return session.Stopped{}, err
	}
	// No prompt may arrive from the vendor's app once the stop has begun.
	// One that already runs finishes as any turn.
	if err = p.authority.SetRemote(ctx, r.Launch, i, false); err != nil {
		return session.Stopped{}, err
	}
	// Preserve admitted capability work while input is gated and the native turn
	// drains. Graceful move must not revoke a held model/tool request mid-turn.
	if !r.ActualStopped {
		if err = p.quiesceNative(ctx, &r, i); err != nil {
			return session.Stopped{}, err
		}
	}
	if !harness.ProvesCompletion(r.Launch.Harness) && !r.NativeQuiet {
		return session.Stopped{}, fmt.Errorf("%s graceful completion acknowledgement unavailable", r.Launch.Harness)
	}
	if err = p.authority.Revoke(ctx, r.Launch, i); err != nil {
		if stopErr := p.engine.Stop(ctx, *r.Agent); stopErr == nil {
			r.ActualStopped = true
			_ = p.save(r)
		}
		return session.Stopped{}, err
	}
	if !r.ActualStopped {
		if err = p.engine.Stop(ctx, *r.Agent); err != nil {
			return session.Stopped{}, err
		}
		r.ActualStopped = true
		if err = p.save(r); err != nil {
			return session.Stopped{}, err
		}
	}

	if !r.writerKnown() {
		return session.Stopped{}, errors.New("initial native UUID remains unknown")
	}
	if err = p.seal(ctx, &r, i); err != nil {
		stopped, stoppedErr := p.stopped(r)
		return stopped, errors.Join(fmt.Errorf("%w: %w", session.ErrUsageUnsealed, err), stoppedErr)
	}
	if r.Kept == 0 && r.CheckpointDigest == "" {
		helper, err := p.engine.Observe(ctx, *r.Helper)
		if err != nil {
			return session.Stopped{}, err
		}
		if helper.Status == exitedStatus {
			err = p.keepWithoutHelper(&r)
		} else {
			err = p.keep(ctx, &r)
		}
		if err != nil {
			return session.Stopped{}, err
		}
	}
	if err = p.commit(&r, evStopped); err != nil {
		return session.Stopped{}, err
	}
	// Retain every receipt and checkpoint before asking the helper to unmount.
	// Cleanup failure cannot erase the durable source stop and sealed receipt.
	_ = p.engine.FinishHelper(ctx, *r.Helper)
	_ = p.engine.Stop(ctx, *r.Helper)
	_ = p.engine.Stop(ctx, *r.Anchor)
	_ = p.release(ctx, &r)
	return p.stopped(r)
}
func (p *Placement) seal(ctx context.Context, r *placementRecord, i session.Incarnation) error {
	if r.Receipt != nil {
		return nil
	}
	usage, err := p.authority.Seal(ctx, r.Launch, i)
	if err != nil {
		return err
	}
	if err = session.CheckUsage(r.Launch.Allowances, usage); err != nil {
		return err
	}
	r.Receipt = &session.Receipt{Launch: r.Launch, Incarnation: i, Usage: usage}
	return p.save(*r)
}
func (p *Placement) Abort(ctx context.Context, l session.Launch, i session.Incarnation) (session.Observation, error) {
	o := session.Observation{Launch: l, Incarnation: i, State: session.PlacementUnknown}
	unlock, err := p.lockOperation(l)
	if err != nil {
		return o, err
	}
	defer unlock()
	r, err := p.bound(l, i)
	if err != nil {
		return o, err
	}
	return p.abort(ctx, r, i)
}

func (p *Placement) abort(ctx context.Context, r placementRecord, i session.Incarnation) (session.Observation, error) {
	o := session.Observation{Launch: r.Launch, Incarnation: i, State: session.PlacementUnknown}
	var err error
	if r.Phase == phaseStopped || r.Phase == phaseAborted {
		// A retained receipt cannot substitute for current exact writer evidence.
		// Only this placement's own recorded removal replaces that evidence.
		if !r.Removed {
			if err = p.fenced(ctx, r); err != nil {
				return o, err
			}
			if r.Receipt == nil {
				// Retry existing accounting after a transient failure; Seal never
				// initializes a missing account or changes an existing receipt.
				_ = p.seal(ctx, &r, i)
			}
			_ = p.release(ctx, &r)
		}
		s, err := p.stopped(r)
		o.State, o.Stopped = session.PlacementStopped, &s
		return o, err
	}
	// A preparation that never completed is cancelled by AbortPreparation.
	if err = r.admit(evAbort, p.now()); err != nil {
		return o, err
	}
	if err = p.commit(&r, evAbort); err != nil {
		return o, err
	}
	if err = p.authority.Revoke(ctx, r.Launch, i); err != nil {
		if stopErr := p.engine.Stop(ctx, *r.Agent); stopErr == nil {
			r.ActualStopped = true
			_ = p.save(r)
		}
		return o, err
	}
	if err = p.engine.Stop(ctx, *r.Agent); err != nil {
		return o, err
	}
	r.ActualStopped = true
	if err = p.save(r); err != nil {
		return o, err
	}
	// Cancellation does not depend on a completed native turn or a fresh artifact.
	// Missing accounting is explicit; never turn it into zero consumption.
	_ = p.seal(ctx, &r, i)
	if err = p.commit(&r, evAborted); err != nil {
		return o, err
	}
	s, err := p.stopped(r)
	o.Launch, o.State, o.Stopped = r.Launch, session.PlacementStopped, &s
	if r.Helper != nil {
		_ = p.engine.Stop(ctx, *r.Helper)
	}
	if r.Anchor != nil {
		_ = p.engine.Stop(ctx, *r.Anchor)
	}
	_ = p.release(ctx, &r)
	return o, err
}

// fenced confirms the exact agent container is stopped. Once the record says
// this placement is removing its containers, an absent agent is accepted as
// one it removed. Without that record, absence remains an error.
func (p *Placement) fenced(ctx context.Context, r placementRecord) error {
	if r.Removing {
		current, found, err := p.engine.lookup(ctx, r.Execution+"-"+roleAgent, r.Agent.Execution)
		if err != nil {
			return err
		}
		if !found || current.ID != r.Agent.ID {
			return nil
		}
	}
	return p.engine.Stop(ctx, *r.Agent)
}

// releasable reports a durable stop whose receipt and checkpoint are retained,
// or a cancelled preparation that never granted authority. Usage that is still
// unknown keeps the containers so a later Abort can retry sealing.
func (r placementRecord) releasable() bool {
	switch r.Phase {
	case phaseStopped, phaseAborted:
		return r.ActualStopped && r.Receipt != nil
	case phasePreparationAborting:
		return r.ActualStopped
	}
	return false
}

// release removes the visit's containers and workspace volume. It confirms
// every recorded container is stopped and saves Removing before the first
// removal, and Removed after the last, so each retry converges.
func (p *Placement) release(ctx context.Context, r *placementRecord) error {
	if r.Removed || !r.releasable() {
		return nil
	}
	roles := []string{roleAgent, roleHelper, roleAnchor}
	instances := []*Instance{r.Agent, r.Helper, r.Anchor}
	if !r.Removing {
		for _, instance := range instances {
			if instance != nil {
				if err := p.engine.Stop(ctx, *instance); err != nil {
					return err
				}
			}
		}
		r.Removing = true
		if err := p.save(*r); err != nil {
			return err
		}
	}
	for index, instance := range instances {
		if instance != nil {
			if err := p.engine.removeManaged(ctx, *instance, r.Execution+"-"+roles[index]); err != nil {
				return err
			}
		}
	}
	if r.Volume != nil {
		if err := p.engine.RemoveVolume(ctx, *r.Volume); err != nil {
			return err
		}
	}
	r.Removed = true
	return p.save(*r)
}

// AbortPreparation fences an allocation even when preparation failed before it
// could return a native incarnation. Lookup resolves lost create replies but
// never creates or starts resources. Records that never activated grant no
// authority, but a grant initialized during preparation is revoked so that
// every grant ends revoked; this cancellation returns no accounting or native
// continuity receipt.
func (p *Placement) AbortPreparation(ctx context.Context, l session.Launch) error {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := p.load(l)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// A creating record becomes preparation-aborting; a prepared or later one
	// is handed to Abort below.
	if r.Phase == phaseCreating {
		if err = p.commit(&r, evAbortPreparation); err != nil {
			return err
		}
	}
	if r.Removing && r.Phase == phasePreparationAborting {
		_ = p.release(ctx, &r)
		return nil
	}
	// Removed resources are answered from the record, never looked up again.
	for _, role := range []string{roleAnchor, roleHelper, roleAgent} {
		if r.Removing {
			break
		}
		target := &r.Anchor
		switch role {
		case roleHelper:
			target = &r.Helper
		case roleAgent:
			target = &r.Agent
		}
		if err = p.observeResource(ctx, &r, role, target); err != nil {
			return err
		}
	}
	// A volume created just before its record was saved is still this
	// execution's: find it by its fixed name so release removes it too.
	if r.Volume == nil && !r.Removing {
		v, found, err := p.engine.lookupVolume(ctx, r.Execution+"-workspace", r.Launch.AllocationID, p.config.VolumeBytes)
		if err != nil {
			return err
		}
		if found {
			r.Volume = &v
			if err = p.save(r); err != nil {
				return err
			}
		}
	}
	if r.Phase != phasePreparationAborting && r.Agent != nil {
		i, err := p.incarnation(r)
		if err != nil {
			return err
		}
		_, err = p.abort(ctx, r, i)
		return err
	}
	// The creating phase never activated an allocation or the native gate.
	// Persisted cancellation denies every future prepare/activate retry.
	for _, instance := range []*Instance{r.Agent, r.Helper, r.Anchor} {
		if instance != nil {
			if err = p.engine.Stop(ctx, *instance); err != nil {
				return err
			}
		}
	}
	// A grant exists only once the agent container does. Revoke it before
	// recording the stop, so a release never leaves a grant open.
	if r.Agent != nil {
		i, err := p.incarnation(r)
		if err != nil {
			return err
		}
		if err = p.authority.Revoke(ctx, r.Launch, i); err != nil && !errors.Is(err, ErrGrantMissing) {
			return err
		}
	}
	r.ActualStopped = true
	if err = p.save(r); err != nil {
		return err
	}
	_ = p.release(ctx, &r)
	return nil
}

func (p *Placement) observeResource(ctx context.Context, r *placementRecord, role string, target **Instance) error {
	spec := p.spec(*r, role)
	if *target == nil {
		i, found, err := p.engine.lookup(ctx, spec.Name, spec.Execution)
		if err != nil || !found {
			return err
		}
		if err = p.engine.VerifyManaged(ctx, i, spec); err != nil {
			return err
		}
		*target = &i
		return p.save(*r)
	}
	return p.engine.VerifyManaged(ctx, **target, spec)
}
func (p *Placement) Attach(ctx context.Context, l session.Launch, i session.Incarnation, input io.Reader, output io.Writer) error {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return err
	}
	r, err := p.bound(l, i)
	if err != nil {
		unlock()
		return err
	}
	if err = r.admit(evAttach, p.now()); err != nil {
		unlock()
		return fmt.Errorf("docker attachment is not active: %w", err)
	}
	if err = p.verify(ctx, r); err != nil {
		unlock()
		return err
	}
	agent := *r.Agent
	unlock()
	attachCtx, cancel := deadline.At(r.Launch.Deadline).Context(ctx)
	defer cancel()
	return p.engine.AttachNative(attachCtx, agent, input, output)
}

// OpenDialog asks the active visit's supervisor what only its person can end
// and a stop would wait for. Like an attachment it holds no lock meanwhile.
func (p *Placement) OpenDialog(ctx context.Context, l session.Launch, i session.Incarnation) (string, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return "", err
	}
	r, err := p.bound(l, i)
	if err == nil && (r.Phase != phaseActive || r.Agent == nil) {
		unlock()
		return "", nil
	}
	if err == nil {
		err = p.verify(ctx, r)
	}
	unlock()
	if err != nil {
		return "", err
	}
	return harness.NativeDialog(ctx, func(ctx context.Context, op harness.NativeOp) ([]byte, error) {
		return p.engine.NativeOperation(ctx, *r.Agent, op, nil)
	})
}

func (p *Placement) quiesceNative(ctx context.Context, r *placementRecord, i session.Incarnation) error {
	if r.NativeQuiet {
		return nil
	}
	if err := p.verify(ctx, *r); err != nil {
		return err
	}
	state, err := p.engine.Observe(ctx, *r.Agent)
	if err != nil {
		return err
	}
	if state.Running {
		control := func(ctx context.Context, op harness.NativeOp) ([]byte, error) {
			return p.engine.NativeOperation(ctx, *r.Agent, op, nil)
		}
		bind := func(ctx context.Context, thread string) error {
			if err := p.bindThread(ctx, r, i, thread); err != nil {
				return err
			}
			return p.save(*r)
		}
		var thread string
		thread, err = harness.QuiesceNative(ctx, control, r.thread(), r.Launch.Deadline, bind,
			func(ctx context.Context, thread string) error { return p.checkFits(ctx, *r, thread) })
		if errors.Is(err, harness.ErrQuiesceUnacknowledged) && harness.ProvesCompletion(r.Launch.Harness) &&
			p.agentStops(ctx, *r.Agent) {
			// A lost Codex reply is resolved by the actual stopped container.
			// The reply is usually lost because the container exited first.
			err = nil
		}
		if err != nil {
			return err
		}
		// Only a turnless first visit quiesces without a bound thread.
		r.Turnless = thread == ""
	} else if p.endedGracefully(ctx, *r, state) {
		// A stop whose quiesce reply was lost, and whose own call did not
		// see the container stop, as the Kubernetes placement decides.
		r.Turnless = r.thread() == ""
	} else if err = p.recordExit(ctx, r, i, state); err != nil {
		return err
	}
	r.NativeQuiet = true
	return p.save(*r)
}

// overLimit is what a stop waits for when only a higher limit saves the work.
const overLimit = "a higher local.maxCheckpointBytes (64 MiB at most): change config.json, run sproozi service stop " +
	"--leave-running and sproozi service start, then stop again"

// noRoom is what a stop waits for when the session's volume is too full for the
// copy of Git's objects that a capture makes.
func (r placementRecord) noRoom() string {
	return "room to copy the Git history: delete files in its workspace with docker exec " + r.name(roleAgent) +
		", then stop again"
}

// checkFits holds the stop of a harness that still runs when a higher limit, or
// more room, would save the work.
func (p *Placement) checkFits(ctx context.Context, r placementRecord, thread string) error {
	return session.HoldUntilItSaves(ctx, r.Launch, session.Remedies{Limit: overLimit, Room: r.noRoom()}, func(ctx context.Context) (checkpoint.Fit, error) {
		fit, err := p.engine.CheckCheckpoint(ctx, *r.Helper, p.config.Harness, thread, r.Launch.UnendedTurn(), r.Launch.IncludeIgnored,
			p.config.InstructionDigest, p.config.MaxCheckpointBytes, session.MaxRaisedCheckpointBytes)
		if err != nil || fit != checkpoint.FitSaves {
			p.logf("Checked whether visit %s of execution %s can be saved: %s %v", r.Launch.AllocationID, r.Launch.ExecutionID, fit, err)
		}
		return fit, err
	})
}

// recordExit keeps what the supervisor reported when its harness ended
// without a graceful stop, including why it ended. Only a harness the
// supervisor did not stop itself, or one with no report, falls back to the
// host's clock for the deadline: the host stops a late container itself. A
// visit of a harness whose state proves completion, such as Codex, binds the
// thread of an ended turn it reported, so the stop can still checkpoint that
// conversation; Claude needs its graceful acknowledgement, so its exited visit
// keeps no new checkpoint. A visit its deadline stopped binds the thread it had
// open, whatever the harness (ADR 0101).
func (p *Placement) recordExit(ctx context.Context, r *placementRecord, i session.Incarnation, state Observation) error {
	report, ok := p.engine.ExitReport(ctx, *r.Agent)
	if !ok {
		report = harness.NativeExitReport{Code: state.ExitCode}
	}
	r.Exited = &session.Exit{Code: report.Code, Output: report.Output, Cause: report.Cause}
	r.Open = report.Open
	switch report.Cause {
	case harness.NativeExitDeadline:
		r.Exited.Deadline = true
	case harness.NativeExitSelf, harness.NativeExitFailed:
	default:
		// No report, or a supervisor told to stop: the host's own deadline
		// stop sends that signal.
		r.Exited.Deadline = deadline.At(r.Launch.Deadline).Passed(p.now())
	}
	if (harness.ProvesCompletion(r.Launch.Harness) || r.Launch.Task == "") &&
		report.Thread != "" && report.Thread != r.thread() {
		if err := p.bindThread(ctx, r, i, report.Thread); err != nil {
			return err
		}
	}
	return p.save(*r)
}

// bindThread names, in r, the conversation this visit's own stop or exit
// reported. Nothing else may change it. A first visit also binds it with the
// gateway owner, whose launch named none.
func (p *Placement) bindThread(ctx context.Context, r *placementRecord, i session.Incarnation, thread string) error {
	if r.fresh() {
		if err := p.authority.BindNative(ctx, r.Launch, i, thread); err != nil {
			return err
		}
	}
	r.Thread = thread
	return nil
}

// endedGracefully reports, for a stop that finds the agent container already
// stopped, that this placement's own quiesce stopped it and its reply was
// lost: a harness whose state proves completion, a supervisor that exited 0
// and output, read, that holds no exit report. The supervisor writes one for
// every other ending (ADR 0038, ADR 0083). A Claude Code container never
// proves its turn, so its ending is always an exit.
func (p *Placement) endedGracefully(ctx context.Context, r placementRecord, state Observation) bool {
	if !harness.ProvesCompletion(r.Launch.Harness) || state.ExitCode != 0 {
		return false
	}
	logs, err := p.engine.ExitLogs(ctx, *r.Agent)
	return err == nil && !bytes.Contains(logs, []byte(harness.NativeExitReportPrefix))
}

// agentStops reports whether the agent container is observed stopped within
// a few seconds, as it is when quiesce ended the supervisor before its reply
// reached the caller.
func (p *Placement) agentStops(ctx context.Context, agent Instance) bool {
	for range 40 {
		observed, err := p.engine.Observe(ctx, agent)
		if err != nil {
			return false
		}
		if !observed.Running && observed.PID == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return false
}

// captureFailure maps a failed capture command onto the shared rule
// (session.FallsBack, ADR 0083). The helper's checkpoint.ExitStateRefused is
// a refusal of the fenced state, session.ErrUncapturable. Its
// ExitCaptureFailed, a Docker or exec failure, a killed helper and any other
// code fail the stop, and its retry captures again. Code 1 is what a helper
// image older than the codes returns for every failure, which cannot be told
// apart: this placement keeps what it did before the codes and treats it as a
// refusal after an exit, so an exited visit still finishes its stop keeping what it started
// from, and a newer image says which it is. The docker CLI also exits 1 for
// its own failures, so code 1 counts as the helper's only when the error
// carries the helper's own failure line from its standard error; any other
// code 1 fails the stop. The legacy mapping goes once images older than the
// codes are no longer supported.
func captureFailure(err error, harnessExited bool) error {
	code, exited := checkpoint.HelperExitCode(err)
	if errors.Is(err, checkpoint.ErrStateRefused) || exited && code == checkpoint.ExitStateRefused || harnessExited && olderHelper(err) {
		return fmt.Errorf("%w: %w", session.ErrUncapturable, err)
	}
	return err
}

// olderHelper reports a capture that failed as every command of a helper
// older than the result codes, or than that command, does.
func olderHelper(err error) bool {
	code, exited := checkpoint.HelperExitCode(err)
	return exited && code == 1 && strings.Contains(err.Error(), checkpoint.HelperFailurePrefix)
}

// keep retains what the fenced visit keeps, by the rule every placement
// shares (session.StopKeeps). A turnless visit had no conversation; its
// workspace is the one it started from, which the execution retains, so
// nothing is captured. An interactive visit whose agent ended otherwise keeps its
// files and the conversation that was open in it. A task's keeps a checkpoint only
// when a harness whose state proves completion, such as Codex, reported a
// completed conversation that validates. A captured state that does not validate is
// given up and logged; any other failure fails the stop, and its retry captures
// again.
func (p *Placement) keep(ctx context.Context, r *placementRecord) error {
	end := r.end(harness.ProvesCompletion(r.Launch.Harness))
	kept, err := session.Keep(ctx, end, func(k session.Kept) error {
		if k == session.KeptFiles {
			return p.captureFiles(ctx, r)
		}
		return p.capture(ctx, r)
	}, func(next session.Kept, err error) {
		p.logf("Discarded the captured state of stopped visit %s of execution %s and kept the %s: %v",
			r.Launch.AllocationID, r.Launch.ExecutionID, next, err)
		r.Exited = r.Exited.CouldNotSave()
	})
	if err != nil || kept != session.KeptInput && kept != session.KeptWorkspace {
		return err
	}
	return p.retainKept(r, kept, "")
}

// retainKept records what the stop kept, and is the only place that does: the
// checkpoint, the conversation it holds and what was lost are saved together, so
// they always agree, and no repeat of the stop decides again. Only a capture holds the conversation the visit ended in;
// anything else has the one it started from.
func (p *Placement) retainKept(r *placementRecord, k session.Kept, digest string) error {
	r.Exited.Kept(r.Launch, k, r.Open)
	if k != session.KeptCapture && !r.fresh() {
		r.Thread = ""
	}
	r.CheckpointDigest, r.Kept = digest, k
	return p.save(*r)
}

// keepWithoutHelper retains what a fenced visit keeps once its checkpoint
// helper has ended, as at the end of session.SaveGrace: nothing restarts it and
// the workspace it held is gone. The session keeps what the visit started from
// and, unless the visit had nothing else to keep, its exit says so, as on the
// Kubernetes placement.
func (p *Placement) keepWithoutHelper(r *placementRecord) error {
	if r.Turnless {
		return nil
	}
	r.Exited = r.Exited.Unsaved()
	kept := session.KeptInput
	if r.fresh() {
		kept = session.KeptWorkspace
	}
	return p.retainKept(r, kept, "")
}

// input is what the visit was prepared from.
func (p *Placement) input(r placementRecord) ([]byte, error) {
	data, err := p.read(operationKey(r.Launch)+".input", p.config.MaxCheckpointBytes)
	if err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) != r.InputDigest {
		err = errors.New("docker prepare input changed")
	}
	return data, err
}

// captureFiles retains the workspace the stopped visit left, with the
// conversation it started from, if any.
func (p *Placement) captureFiles(ctx context.Context, r *placementRecord) error {
	if err := p.engine.VerifyManaged(ctx, *r.Helper, p.spec(*r, roleHelper)); err != nil {
		return err
	}
	// An older helper doesn't know this command, so it refuses the files.
	files, err := checkpoint.CaptureTwice(func() ([]byte, error) {
		return p.engine.CaptureFiles(ctx, *r.Helper, r.Launch.IncludeIgnored, p.config.MaxCheckpointBytes)
	})
	if err != nil {
		return captureFailure(err, true)
	}
	if r.fresh() {
		digest := fmt.Sprintf("%x", sha256.Sum256(files))
		if err = p.retain("out-"+digest+".workspace", files, true); err != nil {
			return err
		}
		r.FilesDigest = digest
		return p.retainKept(r, session.KeptFiles, "")
	}
	input, err := p.input(*r)
	if err != nil {
		return err
	}
	data, meta, err := checkpoint.WithFiles(input, files, p.config.MaxCheckpointBytes)
	if err != nil {
		return fmt.Errorf("%w: %w", session.ErrUncapturable, err)
	}
	if err = p.retain("out-"+meta.SHA256+".checkpoint", data, true); err != nil {
		return err
	}
	return p.retainKept(r, session.KeptFiles, meta.SHA256)
}

// capture retains the stopped visit's checkpoint.
func (p *Placement) capture(ctx context.Context, r *placementRecord) error {
	if err := p.engine.VerifyManaged(ctx, *r.Helper, p.spec(*r, roleHelper)); err != nil {
		return err
	}
	take := func(unended harness.UnendedTurn) ([]byte, error) {
		return checkpoint.CaptureTwice(func() ([]byte, error) {
			return p.engine.CaptureCheckpoint(ctx, *r.Helper, p.config.Harness, r.thread(), unended, r.Launch.IncludeIgnored, p.config.MaxCheckpointBytes)
		})
	}
	unended := r.Launch.UnendedTurn()
	data, err := take(unended)
	if unended != "" && olderHelper(err) {
		data, err = take("")
	}
	if err != nil {
		return captureFailure(err, r.Exited != nil)
	}
	// What came back is the fenced state's checkpoint: a failure of these
	// checks is the state's, and capturing again finds the same.
	if err = checkpoint.ValidateContinuity(data, p.config.Harness, p.config.InstructionDigest, p.config.MaxCheckpointBytes); err != nil {
		return fmt.Errorf("%w: %w", session.ErrUncapturable, err)
	}
	meta, err := checkpoint.Inspect(data, p.config.MaxCheckpointBytes)
	if err != nil || meta.Harness != r.Launch.Harness || meta.ThreadID != r.thread() {
		return fmt.Errorf("%w: docker capture identity mismatch", session.ErrUncapturable)
	}
	if err = p.retain("out-"+meta.SHA256+".checkpoint", data, true); err != nil {
		return err
	}
	return p.retainKept(r, session.KeptCapture, meta.SHA256)
}

// supervisorGrace is how long after the deadline the host leaves the agent to
// its supervisor, which looks at its clock every second and knows which
// conversation is open.
const supervisorGrace = 3 * time.Second

// Exited reports whether an active visit's agent container has stopped
// without a stop being requested: its harness exited on its own, or reached
// its deadline, when Exited stops the container itself.
func (p *Placement) Exited(ctx context.Context, l session.Launch, i session.Incarnation) (bool, error) {
	unlock, err := p.lockOperation(l)
	if err != nil {
		return false, err
	}
	defer unlock()
	r, err := p.bound(l, i)
	if err != nil {
		return false, err
	}
	if r.Phase != phaseActive || r.ActualStopped || r.Agent == nil {
		return false, nil
	}
	state, err := p.engine.Observe(ctx, *r.Agent)
	if err != nil {
		return false, err
	}
	if state.Running && deadline.At(r.Launch.Deadline).Passed(p.now().Add(-supervisorGrace)) {
		// The supervisor ends its harness at the deadline, but its clock can
		// run late after the host slept; the host's clock decides.
		if err = p.engine.Stop(ctx, *r.Agent); err != nil {
			return false, err
		}
		if state, err = p.engine.Observe(ctx, *r.Agent); err != nil {
			return false, err
		}
	}
	return !state.Running && state.PID == 0, nil
}
