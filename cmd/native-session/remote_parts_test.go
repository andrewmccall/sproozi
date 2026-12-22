package main

import (
	"testing"

	"github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// Remote control needs three parts: the registry's fact, the supervisor's
// adapter and the gateway's routes. A harness has all of them or none, and
// one with none is refused before it is asked.
func TestEveryRemoteControlledHarnessHasAnAdapterAndRoutes(t *testing.T) {
	routes := 0
	for _, kind := range harness.ManagedKinds() {
		adapter, err := adapterFor(kind)
		if err != nil {
			t.Fatal(err)
		}
		fact := harness.RemoteControlled(kind)
		if (adapter.remote != nil) != (fact != nil) {
			t.Errorf("%s has a Remote fact %v and a supervisor adapter %v", kind, fact != nil, adapter.remote != nil)
		}
		if fact == nil {
			if got := harness.UnofferedRemote(kind, true, "", "name 0a7c5e1e"); got != harness.RemoteReasonHarness {
				t.Errorf("%s without remote control is refused for %q", kind, got)
			}
			continue
		}
		if fact.App == "" || fact.SignIn == "" || (fact.Link == nil) == (fact.Pairing == nil) {
			t.Errorf("%s leaves part of its Remote fact empty", kind)
		}
		h, err := harness.Managed(kind)
		if err != nil {
			t.Fatal(err)
		}
		provider, ok := model.ProviderFor(h.Provider(true))
		if !ok || len(provider.Remote) == 0 || provider.RemoteAuthority == "" {
			t.Errorf("%s's provider serves no remote control", kind)
		}
		routes++
	}
	for _, provider := range model.Providers() {
		if len(provider.Remote) != 0 {
			routes--
		}
	}
	if routes != 0 {
		t.Error("a provider serves remote control for no harness")
	}
}
