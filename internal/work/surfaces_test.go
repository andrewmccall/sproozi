package work

// The remote executor serves two surfaces over one placement: the placement
// protocol (/v1/*) for the executions this machine's service owns, and the
// owner requests (/work/*) for the sessions the executor owns. Each
// execution has one owner, and only its owner takes a step on it.

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

var surfaceTask, surfaceHome = strings.Repeat("t", 32), strings.Repeat("h", 32)

// executorServer serves both surfaces as cmd/session-profile does: one
// placement, one home authorizer, one Stops.
func executorServer(t *testing.T, c Config, p *fixturePlacement, o *Owner) *httptest.Server {
	t.Helper()
	h, err := NewExecutorHandler(o, surfaceTask, profile.Config{
		Harness: c.Harness, Principal: c.Principal, Authorizer: homeToken(surfaceHome), Placement: c.Placement,
		InstructionDigest: c.InstructionDigest, Allowances: c.Allowances, MaxDuration: c.MaxDuration,
		MaxCheckpointBytes: c.MaxCheckpointBytes, Backend: p, Profiles: p, Stops: c.Stops,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// send posts body as JSON with bearer and returns the status and answer.
func send(t *testing.T, s *httptest.Server, bearer, path string, body any) (int, []byte) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+bearer)
	r.Header.Set("Content-Type", "application/json")
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

// sessionInfo reads the session through /work/info.
func sessionInfo(t *testing.T, s *httptest.Server, id string) View {
	t.Helper()
	var v View
	status, body := send(t, s, surfaceHome, "/work/info", reference{ID: id})
	if err := json.Unmarshal(body, &v); err != nil || status != http.StatusOK {
		t.Fatalf("info: %d %s", status, body)
	}
	return v
}

// resumedActive starts an interactive session, stops and resumes it through
// /work as the CLI does, and rebuilds the resumed visit's exact launch from
// what the home principal chose and what /work/info shows. Only a resumed
// visit carries the thread and checkpoint every placement request needs.
func resumedActive(t *testing.T) (*httptest.Server, *fixturePlacement, View, session.Launch) {
	t.Helper()
	c, p := fixture(t)
	c.exitInterval = 5 * time.Millisecond
	c.Stops = &profile.Stops{}
	o := openOwner(t, c)
	s := executorServer(t, c, p, o)
	q := interactiveRequest()
	if status, body := send(t, s, surfaceHome, "/work/run", q); status != http.StatusOK {
		t.Fatalf("run: %d %s", status, body)
	}
	id := o.sessionID(q.RequestID)
	waitPhase(t, o, id, phaseActive)
	if status, body := send(t, s, surfaceHome, "/work/stop", reference{ID: id, OperationID: uuid.NewString()}); status != http.StatusOK {
		t.Fatalf("stop: %d %s", status, body)
	}
	retained := sessionInfo(t, s, id)
	resume := uuid.NewString()
	if status, body := send(t, s, surfaceHome, "/work/resume", resumption{ID: id, OperationID: resume}); status != http.StatusOK {
		t.Fatalf("resume: %d %s", status, body)
	}
	waitPhase(t, o, id, phaseActive)
	v := sessionInfo(t, s, id)
	launch := session.Launch{Harness: v.Harness, ExecutionID: v.ExecutionID, OperationID: resume,
		AllocationID: v.AllocationID, Epoch: 1, Placement: v.Placement, InstructionDigest: c.InstructionDigest,
		ThreadID: retained.ThreadID, CheckpointDigest: retained.CheckpointDigest,
		Deadline: v.Deadline, Allowances: c.Allowances, Login: v.Login,
		RemoteName: harness.RemoteName(v.Harness, "", id, false)}
	p.mu.Lock()
	launched := p.launches[len(p.launches)-1]
	p.mu.Unlock()
	// The Kubernetes placement identifies a visit by session.SameLaunch.
	if !session.SameLaunch(launch, launched) || v.Incarnation == nil {
		t.Fatalf("rebuilt launch differs:\n%+v\n%+v", launch, launched)
	}
	return s, p, v, launch
}

// placementCounts is how many steps the placement took.
func placementCounts(p *fixturePlacement) [4]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return [4]int{p.initial, p.active, p.stops, p.aborts}
}

// conflict checks a placement request's answer: 409 conflict.
func conflict(t *testing.T, action string, status int, body []byte) {
	t.Helper()
	if status != http.StatusConflict || strings.TrimSpace(string(body)) != `{"version":1,"error":"conflict"}` {
		t.Fatalf("/v1/%s of an execution the executor owns: %d %.200s", action, status, body)
	}
}

// A placement stop of a visit the executor's own session runs is refused, so
// the session stays as the catalogue says: active, attachable, and stopped
// by its owner.
func TestPlacementProtocolCannotStopAnExecutorOwnedVisit(t *testing.T) {
	t.Parallel()
	s, p, v, launch := resumedActive(t)
	before := placementCounts(p)
	status, body := send(t, s, surfaceHome, "/v1/stop", map[string]any{"version": 1, "launch": launch, "incarnation": v.Incarnation})
	conflict(t, "stop", status, body)
	if after := placementCounts(p); after != before {
		t.Fatalf("the placement took a step: %v, then %v", before, after)
	}
	if after := sessionInfo(t, s, v.ID); after.Phase != phaseActive || after.Problem != "" {
		t.Fatalf("the catalogue changed: %+v", after)
	}
	frames := `{"op":"write","data":"aGk="}` + "\n"
	if status, output := attach(t, s, surfaceHome, `{"id":"`+v.ID+`"}`+"\n"+frames); status != http.StatusOK || output != frames {
		t.Fatalf("attach after the refused stop: %d %q", status, output)
	}
	status, body = send(t, s, surfaceHome, "/work/stop", reference{ID: v.ID, OperationID: uuid.NewString()})
	var stopped View
	if err := json.Unmarshal(body, &stopped); err != nil || status != http.StatusOK || stopped.Phase != PhaseRetained {
		t.Fatalf("the owner's stop: %d %s", status, body)
	}
}

// The same for an abort, and for a preparation of another visit of the
// execution, which would claim its next epoch.
func TestPlacementProtocolCannotAbortOrPrepareAnExecutorOwnedExecution(t *testing.T) {
	t.Parallel()
	s, p, v, launch := resumedActive(t)
	before := placementCounts(p)
	status, body := send(t, s, surfaceHome, "/v1/abort", map[string]any{"version": 1, "launch": launch, "incarnation": v.Incarnation})
	conflict(t, "abort", status, body)
	next := launch
	next.OperationID, next.AllocationID, next.Epoch = uuid.NewString(), uuid.NewString(), launch.Epoch+1
	p.mu.Lock()
	data := bytes.Clone(p.data)
	p.mu.Unlock()
	status, body = send(t, s, surfaceHome, "/v1/prepare", map[string]any{"version": 1, "launch": next, "checkpoint": data})
	conflict(t, "prepare", status, body)
	if after := placementCounts(p); after != before {
		t.Fatalf("the placement took a step: %v, then %v", before, after)
	}
	// Let the exit sweep, every 5ms here, check the session many times.
	checks := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.exitChecks
	}
	if from := checks(); !testutil.Eventually(30*time.Second, func() bool { return checks() >= from+20 }) {
		t.Fatalf("the exit sweep checked the session %d times, want 20", checks()-from)
	}
	if after := sessionInfo(t, s, v.ID); after.Phase != phaseActive || after.Problem != "" {
		t.Fatalf("the catalogue changed: %+v", after)
	}
}

// The work token never reaches the placement protocol.
func TestWorkTokenCannotUsePlacementProtocol(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	s := executorServer(t, c, p, openOwner(t, c))
	for _, action := range []string{"prepare", "activate", "stop", "inspect", "abort", "abort-preparation", "exited", "attach", "describe"} {
		if status, body := send(t, s, surfaceTask, "/v1/"+action, map[string]any{"version": 1}); status != http.StatusUnauthorized {
			t.Errorf("the work token reached /v1/%s: %d %s", action, status, body)
		}
	}
}

// The owner requests name sessions and reach only the executions the
// executor recorded. A visit this machine's service owns, prepared through
// the placement protocol, is beyond every one of them, even when a request
// names its execution, and the placement protocol still serves it.
func TestOwnerRequestsCannotReachAHomeOwnedVisit(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.Stops = &profile.Stops{}
	s := executorServer(t, c, p, openOwner(t, c))
	p.mu.Lock()
	data, meta := bytes.Clone(p.data), p.meta
	p.mu.Unlock()
	launch := session.Launch{Harness: c.Harness, ExecutionID: uuid.NewString(), OperationID: uuid.NewString(),
		AllocationID: uuid.NewString(), Epoch: 2, Placement: c.Placement, InstructionDigest: c.InstructionDigest,
		ThreadID: meta.ThreadID, CheckpointDigest: meta.SHA256, Deadline: time.Now().Add(c.MaxDuration / 2).UTC(),
		Allowances: c.Allowances}
	status, body := send(t, s, surfaceHome, "/v1/prepare", map[string]any{"version": 1, "launch": launch, "checkpoint": data})
	var prepared struct {
		Incarnation *session.Incarnation `json:"incarnation"`
	}
	if err := json.Unmarshal(body, &prepared); err != nil || status != http.StatusOK || prepared.Incarnation == nil {
		t.Fatalf("/v1/prepare of a home-owned visit: %d %.200s", status, body)
	}
	visit := map[string]any{"version": 1, "launch": launch, "incarnation": prepared.Incarnation}
	if status, body = send(t, s, surfaceHome, "/v1/activate", visit); status != http.StatusOK {
		t.Fatalf("/v1/activate of a home-owned visit: %d %.200s", status, body)
	}
	before := placementCounts(p)
	id := launch.ExecutionID
	for path, request := range map[string]any{
		"/work/info":    reference{ID: id},
		"/work/stop":    reference{ID: id, OperationID: uuid.NewString()},
		"/work/cancel":  reference{ID: id, OperationID: uuid.NewString()},
		"/work/recover": reference{ID: id},
		"/work/begin":   reference{ID: id, OperationID: uuid.NewString()},
		"/work/claim":   reference{ID: id, OperationID: uuid.NewString(), Digest: meta.SHA256},
		"/work/resume":  resumption{ID: id, OperationID: uuid.NewString()},
		"/work/remove":  removal{ID: id},
	} {
		if status, body := send(t, s, surfaceHome, path, request); status != http.StatusBadRequest {
			t.Errorf("%s of a home-owned execution: %d %s", path, status, body)
		}
	}
	if status, output := attach(t, s, surfaceHome, `{"id":"`+id+`"}`+"\n"); status != http.StatusBadRequest {
		t.Errorf("/work/attach of a home-owned execution: %d %s", status, output)
	}
	status, body = send(t, s, surfaceHome, "/work/list", SessionQuery{})
	if status != http.StatusOK || strings.Contains(string(body), id) {
		t.Errorf("/work/list: %d %s", status, body)
	}
	if after := placementCounts(p); after != before {
		t.Fatalf("an owner request took a step on the placement: %v, then %v", before, after)
	}
	if status, body = send(t, s, surfaceHome, "/v1/stop", visit); status != http.StatusOK {
		t.Fatalf("/v1/stop of a home-owned visit: %d %.200s", status, body)
	}
}
