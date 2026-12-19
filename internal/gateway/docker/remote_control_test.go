package docker_test

import (
	"testing"

	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// The switch belongs to one active visit, survives a restart of the service
// and ends with the grant.
func TestRemoteControlBelongsToTheActiveVisit(t *testing.T) {
	f := newOwner(t)
	f.launch.RemoteName = "repository 0a7c5e1e"
	token := f.initialized(t)
	if err := f.owner.SetRemote(t.Context(), f.launch, f.instance, true); err == nil {
		t.Fatal("a visit that isn't active was switched on")
	}
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	grant, err := f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(when string, want modelgateway.RemoteAccess) {
		t.Helper()
		if got := f.owner.Remote(t.Context(), grant); got != want {
			t.Fatalf("%s: access %d, want %d", when, got, want)
		}
	}
	expect("before the switch", modelgateway.RemoteOffered)
	if err = f.owner.SetRemote(t.Context(), f.launch, f.instance, true); err != nil {
		t.Fatal(err)
	}
	expect("on", modelgateway.RemoteOn)
	other := *grant
	other.Execution.UID = "another-container"
	if f.owner.Remote(t.Context(), &other) != modelgateway.RemoteNone ||
		f.owner.Remote(t.Context(), &gateway.ExecutionGrant{}) != modelgateway.RemoteNone {
		t.Fatal("another execution has this one's remote control")
	}
	if err = f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	if f.owner, err = gatewaydocker.Open(f.config); err != nil {
		t.Fatal(err)
	}
	expect("after a restart", modelgateway.RemoteOn)
	if err = f.owner.SetRemote(t.Context(), f.launch, f.instance, false); err != nil {
		t.Fatal(err)
	}
	expect("off", modelgateway.RemoteOffered)
	if err = f.owner.SetRemote(t.Context(), f.launch, f.instance, true); err != nil {
		t.Fatal(err)
	}
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	expect("after the grant ended", modelgateway.RemoteNone)
	if err = f.owner.SetRemote(t.Context(), f.launch, f.instance, false); err != nil {
		t.Fatalf("switching off what ended: %v", err)
	}
	if err = f.owner.SetRemote(t.Context(), f.launch, f.instance, true); err == nil {
		t.Fatal("a revoked visit was switched on")
	}
}

func TestRemoteControlNeedsALaunchThatCanHaveIt(t *testing.T) {
	f := newOwner(t)
	f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.SetRemote(t.Context(), f.launch, f.instance, true); err == nil {
		t.Fatal("a launch without remote control was switched on")
	}
}

// The setting covers every active visit of the service, and no other one.
func TestTheAccountPermissionIsTheServicesSetting(t *testing.T) {
	f := newOwner(t)
	token := f.initialized(t)
	if err := f.owner.Activate(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	grant, err := f.owner.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	other := *grant
	other.Execution.UID = "another-container"
	if !f.owner.Account(t.Context(), grant) || f.owner.Account(t.Context(), &other) || f.owner.Account(t.Context(), nil) {
		t.Fatal("by default the active visit, and only it, has the account permission")
	}
	if err = f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.config.Permissions = nil
	if f.owner, err = gatewaydocker.Open(f.config); err != nil {
		t.Fatal(err)
	}
	if f.owner.Account(t.Context(), grant) {
		t.Fatal("the permission is denied and the visit still has it")
	}
	if err = f.owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.config.Permissions = []harness.Permission{harness.PermissionAccount}
	if f.owner, err = gatewaydocker.Open(f.config); err != nil {
		t.Fatal(err)
	}
	if err = f.owner.Revoke(t.Context(), f.launch, f.instance); err != nil {
		t.Fatal(err)
	}
	if f.owner.Account(t.Context(), grant) {
		t.Fatal("a revoked visit has the account permission")
	}
}
