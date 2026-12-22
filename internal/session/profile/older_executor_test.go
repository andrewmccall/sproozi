package profile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const testRemoteName = "fixture 0a7c5e1e"

// executorBefore040 answers as v0.3.2 does: it describes itself without
// savedSessions, refuses as invalid a launch with a remoteName, and doesn't know the
// actions of remote control.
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
		answer := httptest.NewRecorder()
		h.ServeHTTP(answer, r)
		w.WriteHeader(answer.Code)
		_, _ = w.Write(bytes.Replace(answer.Body.Bytes(), fmt.Appendf(nil, `,"savedSessions":%d`, checkpoint.FormatVersion), nil, 1))
	})
}

// clientOf asks an executor what it takes, as home's client does.
type clientOf struct{ *Client }

func (c clientOf) AdmitStart(ctx context.Context) error {
	d, err := c.Describe(ctx)
	if err != nil {
		return err
	}
	return d.AdmitStart()
}

// A session is not moved to an executor before 0.4.0, which can't read what this
// release saves: it is refused before its visit here is stopped, with the fix. A
// later executor takes it, with its remote control, and gives it back.
func TestASessionIsNotMovedToAnExecutorBefore040(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		wrap  func(http.Handler) http.Handler
		taken bool
	}{
		"before 0.4.0": {executorBefore040, false},
		"current":      {func(h http.Handler) http.Handler { return h }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _, _, l, data := wrappedFixture(t, tc.wrap)
			local := &retainedBackend{data: data, digest: l.CheckpointDigest}
			coordinator, err := session.Open(filepath.Join(testutil.PrivateDir(t), "sessions"),
				map[string]session.Placement{"local": local, l.Placement: clientOf{c}}, testMax)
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
			if !tc.taken {
				if !errors.Is(err, session.ErrStartRefused) || !strings.Contains(err.Error(), "older than 0.4.0") ||
					r.Phase != session.PhaseActive || r.PendingOperation != "" || len(r.Visits) != 0 {
					t.Fatalf("refused: %s, pending %q: %v", r.Phase, r.PendingOperation, err)
				}
				return
			}
			if err != nil || r.Phase != session.PhaseActive || r.Active.Launch.Placement != destination ||
				r.Active.Launch.RemoteName != testRemoteName {
				t.Fatalf("moved there: %s %+v %v", r.Phase, r.Active, err)
			}
			local.state = session.Observation{}
			r, err = coordinator.Move(t.Context(), l.ExecutionID, uuid.NewString(), "local")
			if err != nil || r.Active == nil || r.Active.Launch.RemoteName != testRemoteName {
				t.Fatalf("moved back: %s %+v %v", r.Phase, r.Active, err)
			}
		})
	}
}

// A visit that an earlier release's executor still runs can't have remote control,
// and has none to switch off.
func TestAnExecutorBefore040HasNoRemoteControl(t *testing.T) {
	t.Parallel()
	c, _, _, l, _ := wrappedFixture(t, executorBefore040)
	for on, want := range map[bool]harness.RemoteStatus{true: harness.RemoteUnoffered(harness.RemoteReasonNotOffered),
		false: {State: harness.RemoteOff}} {
		if got, err := c.Remote(t.Context(), l, session.Incarnation{ExecutionID: l.AllocationID, ResourceUID: uuid.NewString()}, on); err != nil || got != want {
			t.Errorf("remote control on %v: %+v %v", on, got, err)
		}
	}
}
