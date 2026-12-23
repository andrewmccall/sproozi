package profile

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
)

const (
	testPodUID        = "2f1f5f1e-90ce-4c53-9a35-41b3a4b3c1d2"
	testWaits         = "its sandbox waits for a node"
	startPendingReply = `{"version":1,"error":"start_pending","waiting":"no room"}`
)

// waitingBackend says of every preparation that it waits, until rounds of them
// were asked for. Then it prepares, or fails with then.
type waitingBackend struct {
	session.Placement
	reason   string
	rounds   int64
	then     error
	prepares atomic.Int64
}

func (b *waitingBackend) Prepare(_ context.Context, l session.Launch, _ []byte) (session.Incarnation, error) {
	if b.prepares.Add(1) <= b.rounds {
		return session.Incarnation{}, &session.StartPending{Reason: b.reason}
	}
	if b.then != nil {
		return session.Incarnation{}, b.then
	}
	return session.Incarnation{ExecutionID: l.AllocationID, ResourceUID: testPodUID}, nil
}

func (b *waitingBackend) Inspect(_ context.Context, l session.Launch) (session.Observation, error) {
	return session.Observation{Launch: l, State: session.PlacementPreparing, Waiting: b.reason}, nil
}

// olderHome drops the header in which a home names the fields it knows.
func olderHome(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(knownFieldsHeader)
		h.ServeHTTP(w, r)
	})
}

// A preparation whose sandbox does not run yet crosses the protocol at once as
// start_pending, and an inspect says so too, each with the reason as bounded
// plain text.
func TestAWaitingStartCrossesTheProtocolWithItsReason(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ reason, want string }{
		"plain":   {testWaits, testWaits},
		"none":    {"", ""},
		"control": {"pulling:\x1b[31m red\nline", "pulling: [31m red line"},
		"long":    {strings.Repeat("a", 600), strings.Repeat("a", 509) + "…"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &waitingBackend{reason: test.reason, rounds: 1}
			c, l := backendFixture(t, b, func(h http.Handler) http.Handler { return h })
			data, _ := artifact(t)
			_, err := c.Prepare(t.Context(), l, data)
			remoteCode(t, err, CodeStartPending, http.StatusServiceUnavailable)
			pending, ok := errors.AsType[*session.StartPending](err)
			if !ok || pending.Reason != test.want || b.prepares.Load() != 1 {
				t.Fatalf("waiting prepare: %v after %d rounds, want %q", err, b.prepares.Load(), test.want)
			}
			if o, err := c.Inspect(t.Context(), l); err != nil || o.State != session.PlacementPreparing || o.Waiting != test.want {
				t.Fatalf("inspect of a waiting start: %+v %v", o, err)
			}
		})
	}
}

// A home from before start_pending repeats nothing by itself, so its one
// request goes on through the rounds, for as long as an older executor waited,
// and then fails as it did. It never sees a field or code it does not know.
func TestAnOlderHomesPrepareGoesOnThroughTheRounds(t *testing.T) {
	t.Parallel()
	limit := func(d time.Duration) func(http.Handler) http.Handler {
		return func(h http.Handler) http.Handler {
			h.(*handler).podWait = d
			return olderHome(h)
		}
	}
	data, _ := artifact(t)
	b := &waitingBackend{reason: testWaits, rounds: 1}
	c, l := backendFixture(t, b, limit(time.Minute))
	if i, err := c.Prepare(t.Context(), l, data); err != nil || i.ResourceUID != testPodUID || b.prepares.Load() != 2 {
		t.Fatalf("an older home's prepare: %+v %v after %d rounds", i, err, b.prepares.Load())
	}
	if o, err := c.Inspect(t.Context(), l); err != nil || o.Waiting != "" {
		t.Fatalf("an older home's inspect: %+v %v", o, err)
	}
	b = &waitingBackend{reason: testWaits, rounds: 100}
	c, l = backendFixture(t, b, limit(0))
	_, err := c.Prepare(t.Context(), l, data)
	remoteCode(t, err, CodeUnavailable, http.StatusServiceUnavailable)
	if errors.Is(err, session.ErrStartPending) {
		t.Fatalf("an older home was told to wait: %v", err)
	}
}

// Only a prepare may be answered start_pending, only with a 503 and a reason
// that is already bounded plain text, and only a preparing visit waits.
func TestStartPendingIsCheckedLikeAnyOtherOutcome(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		action, body string
		status       int
		pending      bool
	}{
		"prepare":        {actionPrepare, startPendingReply, http.StatusServiceUnavailable, true},
		"no reason":      {actionPrepare, `{"version":1,"error":"start_pending"}`, http.StatusServiceUnavailable, true},
		"inspect":        {actionInspect, startPendingReply, http.StatusServiceUnavailable, false},
		"wrong status":   {actionPrepare, startPendingReply, http.StatusConflict, false},
		"control reason": {actionPrepare, `{"version":1,"error":"start_pending","waiting":"a\nb"}`, http.StatusServiceUnavailable, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, l := backendFixture(t, &waitingBackend{}, func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/"+test.action {
						h.ServeHTTP(w, r)
						return
					}
					w.Header().Set(headerContentType, jsonMedia)
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.body))
				})
			})
			data, _ := artifact(t)
			var err error
			if test.action == actionPrepare {
				_, err = c.Prepare(t.Context(), l, data)
			} else {
				_, err = c.Inspect(t.Context(), l)
			}
			if got := errors.Is(err, session.ErrStartPending); got != test.pending || err == nil {
				t.Fatalf("%s answered %s: %v, pending %t", test.action, test.body, err, got)
			}
		})
	}
	l := launch("")
	for _, o := range []observation{{Launch: l, State: session.PlacementAbsent, Waiting: testWaits},
		{Launch: l, State: session.PlacementPreparing, Waiting: "a\nb"}} {
		if err := validateObservation(request{Launch: l}, &o, nil, testMax); err == nil {
			t.Errorf("a %s visit waits for %q", o.State, o.Waiting)
		}
	}
}

// A start that waits can then be denied. Each client gets of both answers only
// what it knows: one that knows no later field is told neither why the start
// waited nor what is limited, and one that knows one of the two gets that one.
func TestAWaitThatEndsInADenialTellsEachClientOnlyWhatItKnows(t *testing.T) {
	t.Parallel()
	const waits = `{"version":1,"error":"start_pending","waiting":"` + testWaits + `"}`
	for known, want := range map[string]struct {
		answers []string
		waiting bool
	}{
		"":                               {[]string{deniedBare}, false},
		"exit.lost":                      {[]string{deniedBare}, false},
		".limited":                       {[]string{deniedLimited}, false},
		observationWaiting:               {[]string{waits, deniedBare}, true},
		".limited," + observationWaiting: {[]string{waits, deniedLimited}, true},
	} {
		t.Run(known, func(t *testing.T) {
			t.Parallel()
			b := &waitingBackend{reason: testWaits, rounds: 1, then: &Rejection{Code: CodeDenied, Limited: []string{testCapability}}}
			c, l := backendFixture(t, b, func(h http.Handler) http.Handler { return h })
			data, _ := artifact(t)
			ask := func(action string, checkpoint []byte) string {
				t.Helper()
				body, err := json.Marshal(request{Version: protocolVersion, Launch: l, Checkpoint: checkpoint})
				if err != nil {
					t.Fatal(err)
				}
				_, got := postAs(t, c, action, known, body)
				return got
			}
			if got := ask(actionInspect, nil); strings.Contains(got, `"waiting"`) != want.waiting {
				t.Errorf("inspect answered %s", got)
			}
			for _, answer := range want.answers {
				got := ask(actionPrepare, data)
				var fields, wanted map[string]any
				if json.Unmarshal([]byte(got), &fields) != nil || json.Unmarshal([]byte(answer), &wanted) != nil ||
					!reflect.DeepEqual(fields, wanted) {
					t.Errorf("prepare answered %s, want %s", got, answer)
				}
			}
			if b.prepares.Load() != 2 {
				t.Errorf("the executor made %d rounds", b.prepares.Load())
			}
		})
	}
}

// What a start waits for and what limits it each belong to one answer. On any
// other the client refuses the whole answer, so it neither waits for nor ends a
// start because of it.
func TestLimitedAndWaitingAreRefusedOnTheWrongAnswer(t *testing.T) {
	t.Parallel()
	const waiting, limited = `,"waiting":"` + testWaits + `"`, `,"limited":["` + testCapability + `"]`
	prepared := `,"incarnation":{"executionId":"%s","resourceUid":"` + testPodUID + `"}`
	for name, test := range map[string]struct {
		status int
		fields string
		good   bool
	}{
		"prepared":               {http.StatusOK, prepared, true},
		"prepared and waiting":   {http.StatusOK, prepared + waiting, false},
		"prepared and limited":   {http.StatusOK, prepared + limited, false},
		"waits and is limited":   {http.StatusServiceUnavailable, `,"error":"start_pending"` + waiting + limited, false},
		"denied and waits":       {http.StatusForbidden, `,"error":"denied"` + waiting, false},
		"denied, both":           {http.StatusForbidden, `,"error":"denied"` + waiting + limited, false},
		"refused and waits":      {http.StatusConflict, `,"error":"refused","reason":"r"` + waiting, false},
		"refused and limited":    {http.StatusConflict, `,"error":"refused","reason":"r"` + limited, false},
		"unavailable and waits":  {http.StatusServiceUnavailable, `,"error":"unavailable"` + waiting, false},
		"unavailable and limits": {http.StatusServiceUnavailable, `,"error":"unavailable"` + limited, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, l := backendFixture(t, &waitingBackend{}, func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var asked request
					if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
						t.Error(err)
					}
					w.Header().Set(headerContentType, jsonMedia)
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(`{"version":1` + strings.ReplaceAll(test.fields, "%s", asked.Launch.AllocationID) + "}"))
				})
			})
			data, _ := artifact(t)
			_, err := c.Prepare(t.Context(), l, data)
			if (err == nil) != test.good || errors.Is(err, session.ErrStartPending) || errors.Is(err, session.ErrStartRefused) {
				t.Fatalf("%s: %v", test.fields, err)
			}
		})
	}
}
