package profile

import (
	"context"
	"errors"
	"net/http"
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
// were asked for.
type waitingBackend struct {
	session.Placement
	reason   string
	rounds   int64
	prepares atomic.Int64
}

func (b *waitingBackend) Prepare(_ context.Context, l session.Launch, _ []byte) (session.Incarnation, error) {
	if b.prepares.Add(1) <= b.rounds {
		return session.Incarnation{}, &session.StartPending{Reason: b.reason}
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
