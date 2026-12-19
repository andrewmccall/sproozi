package registry

import (
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

func TestRemoteControlBelongsToTheActiveRegistration(t *testing.T) {
	s, kube := registry(t, nil)
	s.now = time.Now
	q := registration()
	q.RemoteName, q.OriginalDeadline = "repository 0a7c5e1e", time.Now().Add(time.Hour)
	r, err := s.Create(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	ref := r.Reference
	if _, err = s.BindRun(t.Context(), ref, fixtureRunUID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Prepared(t.Context(), ref, "pod-uid"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetRemote(t.Context(), ref, true); err == nil {
		t.Fatal("a registration that isn't active was switched on")
	}
	if _, err = s.Activate(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	expect := func(when, runUID string, offered, on bool) {
		t.Helper()
		if o, v := Remote(t.Context(), kube, fixtureNamespace, fixtureRunName, runUID); o != offered || v != on {
			t.Fatalf("%s: offered %v, on %v", when, o, v)
		}
	}
	expect("before the switch", fixtureRunUID, true, false)
	if _, err = s.SetRemote(t.Context(), ref, true); err != nil {
		t.Fatal(err)
	}
	expect("on", fixtureRunUID, true, true)
	expect("another run of the name", "other-uid", false, false)
	if _, err = s.SetRemote(t.Context(), ref, false); err != nil {
		t.Fatal(err)
	}
	expect("off", fixtureRunUID, true, false)
	if _, err = s.SetRemote(t.Context(), ref, true); err != nil {
		t.Fatal(err)
	}
	if r, err = s.Stop(t.Context(), ref); err != nil || r.Remote {
		t.Fatalf("stopping kept remote control: %+v %v", r, err)
	}
	expect("stopping", fixtureRunUID, false, false)
	if _, err = s.SetRemote(t.Context(), ref, false); err != nil {
		t.Fatalf("switching off what ended: %v", err)
	}
}

func TestRemoteControlNeedsARegistrationThatOffersIt(t *testing.T) {
	s, _ := registry(t, nil)
	ref := prepared(t, s)
	if _, err := s.Activate(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetRemote(t.Context(), ref, true); err == nil {
		t.Fatal("a registration without remote control was switched on")
	}
}

func TestAPermissionBelongsToTheActiveRegistration(t *testing.T) {
	for _, permissions := range [][]harness.Permission{nil, {"another"}, {"another", harness.PermissionAccount}} {
		s, kube := registry(t, nil)
		s.now = time.Now
		q := registration()
		q.Permissions, q.OriginalDeadline = permissions, time.Now().Add(time.Hour)
		r, err := s.Create(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		access := func(uid string) bool {
			return Permitted(t.Context(), kube, fixtureNamespace, fixtureRunName, uid, harness.PermissionAccount)
		}
		if _, err = s.BindRun(t.Context(), r.Reference, fixtureRunUID); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Prepared(t.Context(), r.Reference, "pod-uid"); err != nil {
			t.Fatal(err)
		}
		if access(fixtureRunUID) {
			t.Fatal("a registration that isn't active has a permission")
		}
		if _, err = s.Activate(t.Context(), r.Reference); err != nil {
			t.Fatal(err)
		}
		if access(fixtureRunUID) != (len(permissions) == 2) || access("other-uid") {
			t.Fatalf("%q: account %v, another run's %v", permissions, access(fixtureRunUID), access("other-uid"))
		}
	}
}
