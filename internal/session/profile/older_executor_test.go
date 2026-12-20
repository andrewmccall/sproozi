package profile

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const testRemoteName = "fixture 0a7c5e1e"

// executorBefore040 answers as v0.3.2 does: it describes itself without
// remoteNames, refuses a launch with a remoteName as invalid, and doesn't know
// the actions of remote control.
func executorBefore040(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(headerContentType, jsonMedia)
		r.Header.Del(knownFieldsHeader)
		body, err := io.ReadAll(r.Body)
		switch {
		case err != nil || bytes.Contains(body, []byte(`"remoteName"`)):
			writeError(w, http.StatusBadRequest, CodeInvalid)
			return
		case strings.HasSuffix(r.URL.Path, ActionRemoteOn), strings.HasSuffix(r.URL.Path, ActionRemoteOff):
			writeError(w, http.StatusNotFound, CodeInvalid)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(w, r)
	})
}

// clientNamed asks an executor what it takes, as home's client does.
type clientNamed struct{ *Client }

func (c clientNamed) TakesRemoteNames(ctx context.Context) (bool, error) {
	d, err := c.Describe(ctx)
	return d.RemoteNames, err
}

// A session that could have remote control still moves to an executor before
// 0.4.0: its visit there has no remote control, and the next one elsewhere can
// have it again.
func TestASessionMovesToAnExecutorBefore040AndBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		wrap  func(http.Handler) http.Handler
		named string
		state harness.RemoteStatus
	}{
		"before 0.4.0": {executorBefore040, "", harness.RemoteUnoffered(harness.RemoteReasonNotOffered)},
		"current":      {func(h http.Handler) http.Handler { return h }, testRemoteName, harness.RemoteStatus{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _, _, l, data := wrappedFixture(t, tc.wrap)
			moveThereAndBack(t, c, l, data, tc.named, tc.state)
		})
	}
}

// moveThereAndBack moves a named session from this machine to c's executor,
// expects it to be launched there as named, asks for remote control if state is
// set, and moves the session back.
func moveThereAndBack(t *testing.T, c *Client, l session.Launch, data []byte, named string, state harness.RemoteStatus) {
	t.Helper()
	local := &retainedBackend{data: data, digest: l.CheckpointDigest}
	coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"),
		map[string]session.Placement{"local": local, l.Placement: clientNamed{c}}, testMax)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	destination := l.Placement
	l.Placement, l.Epoch, l.RemoteName = "local", 1, testRemoteName
	if _, err = coordinator.Create(l, data, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = coordinator.Recover(t.Context(), l.ExecutionID); err != nil {
		t.Fatal(err)
	}
	r, err := coordinator.Move(t.Context(), l.ExecutionID, uuid.NewString(), destination)
	if err != nil || r.Phase != session.PhaseActive || r.Active.Launch.Placement != destination ||
		r.Active.Launch.RemoteName != named {
		t.Fatalf("moved there: %s %+v %v", r.Phase, r.Active, err)
	}
	if state.State != "" {
		for on, want := range map[bool]harness.RemoteStatus{true: state, false: {State: harness.RemoteOff}} {
			if got, err := c.Remote(t.Context(), r.Active.Launch, r.Active.Incarnation, on); err != nil || got != want {
				t.Errorf("remote control on %v: %+v %v", on, got, err)
			}
		}
	}
	local.state = session.Observation{}
	r, err = coordinator.Move(t.Context(), l.ExecutionID, uuid.NewString(), "local")
	if err != nil || r.Active == nil || r.Active.Launch.RemoteName != testRemoteName {
		t.Fatalf("moved back: %s %+v %v", r.Phase, r.Active, err)
	}
}
