package profile

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/google/uuid"
)

// untouchedBackend fails the test when any step reaches it.
type untouchedBackend struct{ t *testing.T }

func (b untouchedBackend) reached(step string) { b.t.Errorf("%s reached the placement", step) }
func (b untouchedBackend) Prepare(context.Context, session.Launch, []byte) (session.Incarnation, error) {
	b.reached("Prepare")
	return session.Incarnation{}, errors.New("reached")
}
func (b untouchedBackend) Activate(context.Context, session.Launch, session.Incarnation) error {
	b.reached("Activate")
	return errors.New("reached")
}
func (b untouchedBackend) Stop(context.Context, session.Launch, session.Incarnation) (session.Stopped, error) {
	b.reached("Stop")
	return session.Stopped{}, errors.New("reached")
}
func (b untouchedBackend) Inspect(context.Context, session.Launch) (session.Observation, error) {
	b.reached("Inspect")
	return session.Observation{}, errors.New("reached")
}
func (b untouchedBackend) Abort(context.Context, session.Launch, session.Incarnation) (session.Observation, error) {
	b.reached("Abort")
	return session.Observation{}, errors.New("reached")
}
func (b untouchedBackend) AbortPreparation(context.Context, session.Launch) error {
	b.reached("AbortPreparation")
	return errors.New("reached")
}
func (b untouchedBackend) Exited(context.Context, session.Launch, session.Incarnation) (bool, error) {
	b.reached("Exited")
	return false, errors.New("reached")
}
func (b untouchedBackend) Attach(context.Context, session.Launch, session.Incarnation, io.Reader, io.Writer) error {
	b.reached("Attach")
	return errors.New("reached")
}
func (b untouchedBackend) StoreProfile(context.Context, string, []byte) error {
	b.reached("StoreProfile")
	return errors.New("reached")
}

// ownedRequests is, for each placement action that names a launch, a valid
// request for l. A new action needs an entry here, so this test decides
// whether it is refused for an execution the executor owns.
func ownedRequests(t *testing.T, l session.Launch, i session.Incarnation, checkpoint []byte) map[string][]byte {
	t.Helper()
	encode := func(r request) []byte {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	visit := encode(request{Version: protocolVersion, Launch: l, Incarnation: &i})
	launchOnly := encode(request{Version: protocolVersion, Launch: l})
	return map[string][]byte{
		actionPrepare:          encode(request{Version: protocolVersion, Launch: l, Checkpoint: checkpoint}),
		actionActivate:         visit,
		actionStop:             visit,
		actionAbort:            visit,
		actionExited:           visit,
		ActionRemoteOn:         visit,
		ActionRemoteOff:        visit,
		actionDialog:           visit,
		actionLeavesOut:        visit,
		actionInspect:          launchOnly,
		actionAbortPreparation: launchOnly,
		actionAttach:           append(visit, '\n'),
	}
}

// Every placement action that names a launch answers conflict for an
// execution the executor's own catalogue owns, before the placement sees
// it: only an execution's owner takes a step on it, and the placement
// protocol is for the executions its caller owns. describe names none.
func TestPlacementActionsRefuseAnExecutionTheExecutorOwns(t *testing.T) {
	t.Parallel()
	data, digest := artifact(t)
	l := launch(digest)
	i := session.Incarnation{ExecutionID: uuid.NewString(), ResourceUID: uuid.NewString()}
	h, err := NewHandler(Config{Harness: l.Harness, Principal: testPrincipal, Authorizer: tokenAuthorizer(testToken),
		Placement: l.Placement, InstructionDigest: l.InstructionDigest, Allowances: l.Allowances, MaxDuration: time.Hour,
		MaxCheckpointBytes: testMax, Backend: untouchedBackend{t}, Profiles: untouchedBackend{t},
		Owned: func(id string) (bool, error) { return id == l.ExecutionID, nil }})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := serve(t, h)
	requests := ownedRequests(t, l, i, data)
	for _, action := range actions {
		if action == actionDescribe {
			if status, body, _ := raw(t, s, "/v1/"+action, []byte(`{"version":1}`), nil); status != http.StatusOK {
				t.Errorf("describe: %d %s", status, body)
			}
			continue
		}
		body, ok := requests[action]
		if !ok {
			t.Errorf("no request for /v1/%s: add one to ownedRequests", action)
			continue
		}
		status, answer, _ := raw(t, s, "/v1/"+action, body, nil)
		if status != http.StatusConflict || strings.TrimSpace(string(answer)) != `{"version":1,"error":"conflict"}` {
			t.Errorf("/v1/%s of an execution the executor owns: %d %s", action, status, answer)
		}
	}
}

// An execution the executor's catalogue does not own reaches the placement,
// and a catalogue that cannot tell refuses as unavailable, before the
// placement sees the request.
func TestPlacementActionsAskWhoOwnsTheExecution(t *testing.T) {
	t.Parallel()
	data, digest := artifact(t)
	backend := &retainedBackend{data: data, digest: digest}
	l := launch(digest)
	asked := make(chan string, 1)
	h, err := NewHandler(Config{Harness: l.Harness, Principal: testPrincipal, Authorizer: tokenAuthorizer(testToken),
		Placement: l.Placement, InstructionDigest: l.InstructionDigest, Allowances: l.Allowances, MaxDuration: time.Hour,
		MaxCheckpointBytes: testMax, Backend: backend,
		Owned: func(id string) (bool, error) { asked <- id; return false, nil }})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := serve(t, h)
	body, _ := json.Marshal(request{Version: protocolVersion, Launch: l, Checkpoint: data})
	if status, answer, _ := raw(t, s, "/v1/"+actionPrepare, body, nil); status != http.StatusOK || backend.prepareCalls != 1 {
		t.Fatalf("prepare of an execution the executor does not own: %d %s", status, answer)
	}
	if id := <-asked; id != l.ExecutionID {
		t.Fatalf("asked about %s, not the launch's execution %s", id, l.ExecutionID)
	}
	h, err = NewHandler(Config{Harness: l.Harness, Principal: testPrincipal, Authorizer: tokenAuthorizer(testToken),
		Placement: l.Placement, InstructionDigest: l.InstructionDigest, Allowances: l.Allowances, MaxDuration: time.Hour,
		MaxCheckpointBytes: testMax, Backend: untouchedBackend{t},
		Owned: func(string) (bool, error) { return false, errors.New("journal unreadable") }})
	if err != nil {
		t.Fatal(err)
	}
	s, _ = serve(t, h)
	inspect, _ := json.Marshal(request{Version: protocolVersion, Launch: l})
	if status, answer, _ := raw(t, s, "/v1/"+actionInspect, inspect, nil); status != http.StatusServiceUnavailable ||
		strings.TrimSpace(string(answer)) != `{"version":1,"error":"unavailable"}` {
		t.Fatalf("inspect when ownership is unknown: %d %s", status, answer)
	}
}
