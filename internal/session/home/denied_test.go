package home

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/session/remote"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

const (
	testToolCapability = "mcp.deepwiki"
	limits             = "it has a usage limit for "
	pathPrepare        = "/v1/prepare"
	pathActivate       = "/v1/activate"
	pathAbort          = "/v1/abort"
)

func units(n int64) session.Allowance {
	return session.Allowance{Units: session.Limit{Bounded: true, Value: n}}
}

// unlimitedWire is wireServiceOf for sessions with no limit for a model or a
// tool, which the executor grants with none.
func unlimitedWire(t *testing.T) (*Service, *placementFixture, *placementFixture, string, *wireExecutor) {
	t.Helper()
	return wireServiceOf(t, map[string]session.Allowance{testCapability: {}, testToolCapability: {}})
}

// limitTool gives the executor a usage limit for the tool alone.
func limitTool(c *profile.Config) { c.Allowances[testToolCapability] = units(5) }

// lose answers path as the executor does, then drops the connection, so home
// never reads the answer.
func (e *wireExecutor) lose(path string) {
	answer := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path != path {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	}
	e.answer.Store(&answer)
}

// A move a cluster denies ends at once: the session is retained with the
// checkpoint its local stop saved, resume continues it here, and the reply
// says that the cluster refused it. It names the capabilities the cluster
// limits, and no other (ADR 0104).
func TestMoveTheClusterDeniesStopsTheSessionWithItsWork(t *testing.T) {
	t.Parallel()
	both := map[string]session.Allowance{testCapability: {}, testToolCapability: {}}
	const unexplained = "the cluster refused it without saying why"
	for name, c := range map[string]struct {
		allowances map[string]session.Allowance
		deny       func(*profile.Config)
		older      bool
		want       []string
		not        []string
	}{
		"a limit where the session has none": {allowances: both, deny: limitTool,
			want: []string{"the cluster refused it, because it has a usage limit for " + testToolCapability + " and this session has none or a larger one"},
			not:  []string{testCapability}},
		"a limit below the session's": {
			allowances: map[string]session.Allowance{testCapability: units(10), testToolCapability: units(10)}, deny: limitTool,
			want: []string{limits + testToolCapability + " and"}, not: []string{testCapability}},
		"two limits": {allowances: both, deny: func(c *profile.Config) {
			c.Allowances = map[string]session.Allowance{testCapability: units(5), testToolCapability: units(5)}
		}, want: []string{limits + testToolCapability + ", " + testCapability + " and"}},
		"other instructions": {allowances: both, deny: func(c *profile.Config) { c.InstructionDigest = strings.Repeat("b", 64) },
			want: []string{unexplained}, not: []string{limits}},
		"a capability it doesn't grant": {allowances: both, deny: func(c *profile.Config) {
			c.Allowances = map[string]session.Allowance{testCapability: units(5)}
		}, want: []string{unexplained}, not: []string{limits}},
		// An executor from before it named the limits: the reply says what
		// this machine knows, as a possibility.
		"an older executor's limit": {allowances: both, deny: limitTool, older: true,
			want: []string{unexplained, "older", testToolCapability + ", " + testCapability}, not: []string{limits}},
		"an older executor, and every limit set": {
			allowances: map[string]session.Allowance{testCapability: units(10), testToolCapability: units(10)},
			deny:       limitTool, older: true, want: []string{unexplained}, not: []string{limits, testCapability, testToolCapability}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, local, remote, repo, executor := wireServiceOf(t, c.allowances)
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			executor.configure(c.deny)
			if c.older {
				answer := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
					r.Header.Del("Sproozi-Known-Fields")
					next.ServeHTTP(w, r)
				}
				executor.answer.Store(&answer)
			}
			r := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
			wantRefusedProblem(t, r, id, "the cluster refused it")
			for _, text := range c.want {
				if !strings.Contains(r.Error, text) {
					t.Errorf("the reply lacks %q: %s", text, r.Error)
				}
			}
			for _, text := range c.not {
				if strings.Contains(r.Error, text) {
					t.Errorf("the reply says %q: %s", text, r.Error)
				}
			}
			if local.stops != 1 || remote.prepares != 0 || remote.activations != 0 {
				t.Fatalf("local stops %d, cluster prepares %d and activations %d", local.stops, remote.prepares, remote.activations)
			}
			wantStoppedAndResumable(t, s, id, local.digest, testNativeUUID)
		})
	}
}

// Only the executor's own denial of the start is a refusal. After anything
// else the destination may hold the session, so it stays pending, and recover
// finishes the move once the executor answers.
func TestAnAmbiguousMoveFailureStillNeedsRecover(t *testing.T) {
	t.Parallel()
	reply := func(status int, body string) func(*wireExecutor) {
		return func(e *wireExecutor) {
			answer := func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if r.URL.Path != pathPrepare {
					next.ServeHTTP(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}
			e.answer.Store(&answer)
		}
	}
	for name, fail := range map[string]func(*wireExecutor){
		"prepare reply lost":       func(e *wireExecutor) { e.lose(pathPrepare) },
		"activate reply lost":      func(e *wireExecutor) { e.lose(pathActivate) },
		"unavailable":              reply(http.StatusServiceUnavailable, `{"version":1,"error":"unavailable"}`),
		"conflict":                 reply(http.StatusConflict, `{"version":1,"error":"conflict"}`),
		"unknown code":             reply(http.StatusForbidden, `{"version":1,"error":"forbidden_here"}`),
		"credentials not accepted": reply(http.StatusUnauthorized, `{"version":1,"error":"denied"}`),
		"denied with a 5xx":        reply(http.StatusServiceUnavailable, `{"version":1,"error":"denied"}`),
		"a proxy's 403":            reply(http.StatusForbidden, `{"message":"forbidden"}`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, remote, repo, executor := unlimitedWire(t)
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			fail(executor)
			r := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
			if r.Error == "" || strings.Contains(r.Error, "work kept") || remote.aborts != 0 {
				t.Fatalf("ambiguous move replied %+v, %d aborts", r, remote.aborts)
			}
			status, err := s.Status(id)
			if err != nil || !session.Phase(status.Phase).Starting() {
				t.Fatalf("after the ambiguous move: %+v %v", status, err)
			}
			executor.answer.Store(nil)
			if r = exchange(t, s, Request{Action: ActionRecover, ID: id}); r.Error != "" || r.Status == nil ||
				r.Status.Phase != string(session.PhaseActive) || r.Status.Placement != testRemote || remote.activations != 1 {
				t.Fatalf("recover replied %+v, %d activations", r, remote.activations)
			}
		})
	}
}

// A denial says nothing of an earlier attempt whose reply was lost, which may
// have left the session prepared at the cluster. The session is given back
// only once the cluster has shown that attempt can't run: until then it
// stays pending, and the reply says so. A cluster whose settings are fixed
// first finishes the move instead.
func TestADenialAfterALostReplyFencesTheEarlierAttempt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		// unproven interrupts the first recover's fence, and proven lets the
		// next one finish.
		unproven, proven func(*wireExecutor, *placementFixture)
		fixed            bool
	}{
		"fenced": {},
		"cluster can't fence it": {
			unproven: func(_ *wireExecutor, p *placementFixture) { p.unreachableAbort = true },
			proven:   func(_ *wireExecutor, p *placementFixture) { p.unreachableAbort = false }},
		"fence reply lost": {
			unproven: func(e *wireExecutor, _ *placementFixture) { e.lose(pathAbort) },
			proven:   func(e *wireExecutor, _ *placementFixture) { e.answer.Store(nil) }},
		"settings fixed": {fixed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, local, remote, repo, executor := unlimitedWire(t)
			id := uuid.NewString()
			startSetup(t, s, id, uuid.NewString(), repo)
			executor.lose(pathPrepare)
			move := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
			if move.Error == "" || remote.prepares != 1 || len(remote.rows) != 1 {
				t.Fatalf("the fixture did not lose a prepared start: %+v, %d prepares", move, remote.prepares)
			}
			executor.answer.Store(nil)
			executor.configure(limitTool)
			if c.fixed {
				executor.configure(func(c *profile.Config) { c.Allowances[testToolCapability] = session.Allowance{} })
				if r := exchange(t, s, Request{Action: ActionRecover, ID: id}); r.Error != "" || r.Status.Placement != testRemote {
					t.Fatalf("recover on the corrected cluster replied %+v", r)
				}
				return
			}
			if c.unproven != nil {
				c.unproven(executor, remote)
				r := exchange(t, s, Request{Action: ActionRecover, ID: id})
				if !r.Rejected || !strings.Contains(r.Error, "has not shown that nothing runs") || strings.Contains(r.Error, "work kept;") ||
					!strings.Contains(r.Error, limits+testToolCapability+" and") {
					t.Fatalf("recover with the earlier attempt unproven replied %+v", r)
				}
				if status, err := s.Status(id); err != nil || !session.Phase(status.Phase).Starting() {
					t.Fatalf("the unproven end was recorded: %+v %v", status, err)
				}
				c.proven(executor, remote)
			}
			r := exchange(t, s, Request{Action: ActionRecover, ID: id})
			wantRefusedProblem(t, r, id, "")
			states := make([]session.PlacementState, 0, 1)
			for _, row := range remote.rows {
				states = append(states, row.State)
			}
			if remote.activations != 0 || !slices.Equal(states, []session.PlacementState{session.PlacementStopped}) {
				t.Fatalf("the earlier attempt was left %v, %d activations", states, remote.activations)
			}
			wantStoppedAndResumable(t, s, id, local.digest, testNativeUUID)
		})
	}
}

// An executor runs one harness and refuses even to end a start of another's,
// so home refuses the move itself, before it stops the session.
func TestMoveToAnotherHarnessesExecutorLeavesTheSessionRunning(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	client, err := remote.NewClient(remote.Executor{Selection: testSelection(remote.DefaultContext), Name: testRemote, Harness: harness.NativeClaude, MaxCheckpointBytes: testLimit})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	s.remotes = map[string]*remote.Client{testRemote: client}
	r := exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
	if !r.Rejected || !strings.Contains(r.Error, "runs Codex, and the cluster executor "+testRemote+" runs Claude Code") {
		t.Fatalf("move to another harness's executor replied %+v", r)
	}
	if status, err := s.Status(id); err != nil || status.Phase != string(session.PhaseActive) || local.stops != 0 {
		t.Fatalf("after the refused move: %+v %v, %d local stops", status, err, local.stops)
	}
}

// A session that waits for its sandbox at a cluster, whose limits then change so
// that they don't allow it, ends like any other denied move: once the cluster has
// shown that nothing runs there, stopped with its work and the capability named.
// Until then it goes on waiting, because nothing asked for the start.
func TestAMoveDeniedAfterItWaitedEndsThroughTheFence(t *testing.T) {
	t.Parallel()
	s, local, cluster, repo, executor := unlimitedWire(t)
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	reason := testWaiting
	cluster.waits.Store(&reason)
	moved := make(chan Response, 1)
	go func() {
		moved <- exchange(t, s, Request{Action: ActionMove, ID: id, OperationID: uuid.NewString(), Destination: testRemote})
	}()
	if !testutil.Eventually(10*time.Second, func() bool {
		status, err := s.Status(id)
		return err == nil && status.Waiting == testWaiting
	}) {
		t.Fatal("the move did not wait")
	}
	executor.configure(func(c *profile.Config) {
		c.Allowances = maps.Clone(c.Allowances)
		limitTool(c)
	})
	cluster.waits.Store(nil)
	r := <-moved
	wantRefusedProblem(t, r, id, "the cluster refused it, because "+limits+testToolCapability+" and")
	if strings.Contains(r.Error, testCapability) || strings.Contains(r.Error, testWaiting) || r.Status == nil || r.Status.Waiting != "" {
		t.Fatalf("the ended move replied %+v", r)
	}
	if local.stops != 1 || cluster.attempts != 1 || cluster.prepares != 0 || cluster.activations != 0 || cluster.aborts != 1 {
		t.Fatalf("%d local stops, and at the cluster %d attempts, %d prepares, %d activations and %d fences",
			local.stops, cluster.attempts, cluster.prepares, cluster.activations, cluster.aborts)
	}
	wantStoppedAndResumable(t, s, id, local.digest, testNativeUUID)
}
