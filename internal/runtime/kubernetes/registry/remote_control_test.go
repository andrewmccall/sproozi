package registry

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// A gateway or controller of v0.3.2 refuses a document with a field it doesn't
// know, and with it every session of the cluster. So what came later stays out
// of the document.
func TestTheDocumentHoldsOnlyWhatV032Reads(t *testing.T) {
	s, kube := registry(t, nil)
	s.now = time.Now
	q := registration()
	q.RemoteName, q.Permissions = "repository 0a7c5e1e", harness.Permissions(nil).Allowed()
	q.OriginalDeadline, q.ProfileDigest, q.Login = time.Now().Add(time.Hour), "sha256:"+strings.Repeat("a", 64), "work"
	r, err := s.Create(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() (Record, error){
		func() (Record, error) { return s.BindRun(t.Context(), r.Reference, fixtureRunUID) },
		func() (Record, error) { return s.Prepared(t.Context(), r.Reference, "pod-uid") },
		func() (Record, error) { return s.Activate(t.Context(), r.Reference) },
		func() (Record, error) { return s.SetRemote(t.Context(), r.Reference, true) },
	} {
		if r, err = step(); err != nil {
			t.Fatal(err)
		}
	}
	if !r.Remote || r.RemoteName != q.RemoteName || !slices.Equal(r.Permissions, q.Permissions) {
		t.Fatalf("read back %+v", r)
	}
	var cm corev1.ConfigMap
	at := client.ObjectKey{Namespace: fixtureNamespace, Name: r.Reference.Name}
	if err = kube.Get(t.Context(), at, &cm); err != nil {
		t.Fatal(err)
	}
	var document struct{ Registration map[string]any }
	top := map[string]any{}
	if err = errors.Join(json.Unmarshal([]byte(cm.Data[dataKey]), &document), json.Unmarshal([]byte(cm.Data[dataKey]), &top)); err != nil {
		t.Fatal(err)
	}
	known := strings.Fields("version registration runUid podUid phase receipt harness principal sessionId epoch operationId " +
		"nativeUuid instructionDigest originalDeadline templateName ceilings workspaceDigest task checkpointDigest " +
		"includeIgnored intendedRunName profileDigest login")
	for field := range top {
		if !slices.Contains(known, field) {
			t.Errorf("v0.3.2 refuses %q", field)
		}
	}
	for field := range document.Registration {
		if !slices.Contains(known, field) {
			t.Errorf("v0.3.2 refuses registration.%s", field)
		}
	}
	// It ends the active phase without switching remote control off.
	cm.Data[dataKey] = strings.Replace(cm.Data[dataKey], `"phase":"`+string(Active), `"phase":"`+string(Stopping), 1)
	if err = kube.Update(t.Context(), &cm); err != nil {
		t.Fatal(err)
	}
	if r, err = s.Get(t.Context(), r.Reference); err != nil || r.Phase != Stopping || r.Remote {
		t.Fatalf("stopped by v0.3.2: %+v %v", r, err)
	}
}
