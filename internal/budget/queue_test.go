package budget

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
)

// These tests drive the calls of one run through Meter.ReserveRequest one
// event at a time: a call arrives, the ledger decides, its reply arrives, the
// store fails, a caller cancels or a call ends. After each event synctest
// waits until every call is blocked, and callQueue.check then holds the
// queue to these promises:
//
//   - A call that runs alone, holding all remaining capacity, has no other
//     call in the ledger or running beside it.
//   - A waiting call is admitted once nothing holds it back: no call waits
//     while none is in flight, and a bounded call waits only for a call that
//     runs alone, for an unbounded call that came first, or because its
//     reservation did not fit and no call has ended since.
//   - A bounded call does not overtake a waiting unbounded call.
//   - A refused reservation is retried only after another call has left, so
//     waiting is never a busy loop.
//   - A cancelled call leaves at once, and a call is refused as exhausted
//     only when nothing remains.
//   - Every call ends, and then the slot and the ledger hold nothing.
//
// The events are the only source of order, so a seed always gives the same
// schedule. The cost is that one event settles before the next: two events at
// the same instant, inside ReserveRequest's own gaps, are not explored.

var (
	errStore   = errors.New("ledger store unavailable")
	errAborted = errors.New("schedule aborted")
)

type callPhase int

const (
	callWaiting callPhase = iota // in ReserveRequest, with no reservation asked for
	callAsked                    // its reservation is at the ledger, not decided
	callDecided                  // the ledger has decided; the reply is on its way
	callRunning                  // admitted
	callDone
)

type callContextKey struct{}

// queuedCall is one call. Its own goroutine writes it while the schedule is
// blocked in synctest.Wait, and the schedule reads it afterwards.
type queuedCall struct {
	label   int
	bounded bool // false: it reserves all remaining capacity from the start
	units   int64

	phase     callPhase
	alone     bool // its latest reservation asked for all remaining capacity
	refused   bool // its latest reservation was refused as exhausted
	attempts  int
	cancelled bool
	failed    bool // the store failed its latest reservation
	err       error

	// The steps at which it last asked for a reservation, ended after
	// running, and left for any reason; 0 is not yet. Only step writes them.
	askedAt, endedAt, leftAt int

	cancel context.CancelFunc
	decide chan bool // true: the ledger decides; false: its store fails
	reply  chan struct{}
	finish chan int64
}

func (c *queuedCall) inFlight() bool {
	return c.phase == callAsked || c.phase == callDecided || c.phase == callRunning
}

func (c *queuedCall) String() string {
	kind := "unbounded"
	if c.bounded {
		kind = fmt.Sprintf("bounded %d", c.units)
	}
	return fmt.Sprintf("call %d (%s)", c.label, kind)
}

// callQueue is one schedule against one account.
type callQueue struct {
	Ledger  // the real memory ledger, behind the Reserve below
	tracker *Tracker
	meter   *Meter
	limit   int64
	slot    *requestSlot
	calls   []*queuedCall
	steps   int
	abort   chan struct{}
	running sync.WaitGroup
	trace   strings.Builder
}

const queueAccount = "run/model.inference"

func newCallQueue(t *testing.T, limit int64) *callQueue {
	q := &callQueue{Ledger: NewMemoryLedger(), limit: limit, abort: make(chan struct{})}
	q.tracker = NewTrackerWithLedger(q)
	q.meter = q.tracker.Meter(queueAccount, api.EndpointBudget{MaxUnits: limit})
	// Holding the slot keeps it readable after the last call has left it.
	q.slot = q.meter.joinSlot()
	t.Cleanup(func() {
		close(q.abort)
		for _, c := range q.calls {
			c.cancel()
		}
		q.running.Wait()
	})
	return q
}

// Reserve is the ledger as a call sees it: it can be slow before and after it
// decides, its store can fail, and it gives up when its caller does.
func (q *callQueue) Reserve(ctx context.Context, key AccountKey, req UsageReservation) (*LedgerReservation, error) {
	c := ctx.Value(callContextKey{}).(*queuedCall)
	c.phase, c.attempts = callAsked, c.attempts+1
	c.alone, c.refused = q.limit > 0 && req.Units == 0, false
	var reservation *LedgerReservation
	err := errStore
	select {
	case works := <-c.decide:
		if c.failed = !works; works {
			reservation, err = q.Ledger.Reserve(ctx, key, req)
		}
	case <-ctx.Done():
		c.phase = callWaiting
		return nil, ctx.Err()
	case <-q.abort:
		return nil, errAborted
	}
	c.phase = callDecided
	select {
	case <-c.reply:
	case <-q.abort:
		return nil, errAborted
	}
	c.phase, c.refused = callWaiting, IsExhausted(err)
	return reservation, err
}

// step applies one event, waits until every call is blocked and checks the
// promises. The events below are its only callers.
func (q *callQueue) step(event string, apply func()) error {
	before := make(map[*queuedCall]queuedCall, len(q.calls))
	for _, c := range q.calls {
		before[c] = *c
	}
	apply()
	synctest.Wait()
	q.steps++
	for _, c := range q.calls {
		if c.attempts > before[c].attempts {
			c.askedAt = q.steps
		}
		if c.phase == callDone && c.leftAt == 0 {
			c.leftAt = q.steps
			if before[c].phase == callRunning {
				c.endedAt = q.steps
			}
		}
	}
	q.relabel(before)
	fmt.Fprintf(&q.trace, "%-34s %s\n", event, q.describe())
	return q.check(before)
}

func (q *callQueue) arrive(t *testing.T, bounded bool, units int64) (*queuedCall, error) {
	ctx, cancel := context.WithCancel(t.Context())
	c := &queuedCall{label: len(q.calls) + 1, bounded: bounded || q.limit == 0, units: units, cancel: cancel,
		decide: make(chan bool), reply: make(chan struct{}), finish: make(chan int64)}
	q.calls = append(q.calls, c)
	return c, q.step(c.String()+" arrives", func() {
		q.running.Go(func() {
			reservation, end, err := q.meter.ReserveRequest(context.WithValue(ctx, callContextKey{}, c), units, 0, bounded, nil)
			if err != nil {
				c.err, c.phase = err, callDone
				return
			}
			c.phase = callRunning
			select {
			case used := <-c.finish:
				if err := reservation.Settle(used, 0); !errors.Is(err, ErrUsageExceeded) {
					c.err = err // usage may pass a bounded reservation
				}
			case <-q.abort:
			}
			end()
			c.phase = callDone
		})
	})
}

func (q *callQueue) decide(c *queuedCall) error {
	return q.step(fmt.Sprintf("ledger decides for call %d", c.label), func() { c.decide <- true })
}

func (q *callQueue) fail(c *queuedCall) error {
	return q.step(fmt.Sprintf("store fails for call %d", c.label), func() { c.decide <- false })
}

func (q *callQueue) reply(c *queuedCall) error {
	return q.step(fmt.Sprintf("reply reaches call %d", c.label), func() { c.reply <- struct{}{} })
}

func (q *callQueue) cancel(c *queuedCall) error {
	return q.step(fmt.Sprintf("caller of call %d cancels", c.label), func() {
		c.cancelled = true
		c.cancel()
	})
}

func (q *callQueue) end(c *queuedCall, used int64) error {
	return q.step(fmt.Sprintf("call %d ends, %d used", c.label, used), func() { c.finish <- used })
}

// relabel keeps a seed's schedule the same on every run. When calls that run
// alone wait together, the Go scheduler picks which is admitted. They are
// interchangeable, so the lowest label goes to the one that was.
func (q *callQueue) relabel(before map[*queuedCall]queuedCall) {
	waited := func(c *queuedCall) bool { return !c.bounded && before[c].attempts == 0 && before[c].label > 0 }
	for i, winner := range q.calls {
		if !waited(winner) || winner.attempts == 0 {
			continue
		}
		for j, loser := range q.calls[:i] {
			if waited(loser) && loser.attempts == 0 && loser.phase == callWaiting {
				winner.label, loser.label = loser.label, winner.label
				q.calls[i], q.calls[j] = loser, winner
				break
			}
		}
	}
}

func (q *callQueue) describe() string {
	names := map[callPhase]string{callWaiting: "waits", callAsked: "asks", callDecided: "decided", callRunning: "runs"}
	var parts []string
	for _, c := range q.calls {
		if c.phase == callDone {
			continue
		}
		part := fmt.Sprintf("%d %s", c.label, names[c.phase])
		if c.alone && c.inFlight() {
			part += " alone"
		}
		parts = append(parts, part)
	}
	return "| " + strings.Join(parts, ", ")
}

// check reports the first promise the queue breaks now that every call is
// blocked. before holds the calls as they were before the latest event.
func (q *callQueue) check(before map[*queuedCall]queuedCall) error {
	var inFlight []*queuedCall
	var alone, unboundedWaits *queuedCall
	lastEnd, lastLeft := 0, 0
	for _, c := range q.calls {
		lastEnd, lastLeft = max(lastEnd, c.endedAt), max(lastLeft, c.leftAt)
		if c.inFlight() {
			inFlight = append(inFlight, c)
			if c.alone {
				alone = c
			}
		}
		if c.phase == callWaiting && !c.bounded {
			unboundedWaits = c
		}
	}
	if alone != nil && len(inFlight) > 1 {
		return fmt.Errorf("%v runs alone, but %d calls are in flight", alone, len(inFlight))
	}
	for _, c := range q.calls {
		var err error
		switch {
		case c.phase == callDone:
			err = q.checkResult(c, before[c].phase != callDone)
		case c.phase == callWaiting && c.cancelled:
			err = fmt.Errorf("%v was cancelled but still waits", c)
		case c.phase == callWaiting && len(inFlight) == 0:
			err = fmt.Errorf("%v waits though no call is in flight: lost wakeup", c)
		case c.phase == callWaiting && c.bounded && alone == nil && unboundedWaits == nil && (!c.refused || lastEnd > c.askedAt):
			err = fmt.Errorf("%v waits though nothing holds it back", c)
		case c.askedAt == q.steps && !c.alone && unboundedWaits != nil:
			err = fmt.Errorf("%v overtook the waiting %v", c, unboundedWaits)
		case c.askedAt == q.steps && !c.alone && c.attempts > 1 && lastLeft <= before[c].askedAt:
			err = q.checkRetry(c, inFlight)
		}
		if err != nil {
			return err
		}
	}
	return q.checkLedger()
}

func (q *callQueue) checkLedger() error {
	state, err := q.tracker.State(queueAccount)
	if err != nil {
		return err
	}
	if q.limit > 0 && state.UnitsUsed+state.ReservedUnits > q.limit {
		return fmt.Errorf("the ledger holds %+v, more than the limit of %d", state, q.limit)
	}
	return nil
}

// checkRetry checks a bounded call that asked again in this step though no
// call has left since it last asked. It may only when nothing that was in
// flight then still is.
func (q *callQueue) checkRetry(c *queuedCall, inFlight []*queuedCall) error {
	for _, other := range inFlight {
		if other != c && other.askedAt < q.steps {
			return fmt.Errorf("%v asked again though no call has left since it last asked: busy loop", c)
		}
	}
	return nil
}

// checkResult checks why a call left; latest is whether it left just now, so
// the ledger still shows what it was refused on.
func (q *callQueue) checkResult(c *queuedCall, latest bool) error {
	switch {
	case c.err == nil:
		return nil
	case errors.Is(c.err, errStore) && c.failed, errors.Is(c.err, context.Canceled) && c.cancelled:
		return nil
	case IsExhausted(c.err) && c.alone:
		state, err := q.tracker.State(queueAccount)
		if latest && (err != nil || state.UnitsUsed < q.limit) {
			return fmt.Errorf("%v was refused as exhausted with capacity left: %+v, %v", c, state, err)
		}
		return nil
	}
	return fmt.Errorf("%v left with an error nothing caused: %w", c, c.err)
}

// checkEmpty checks, once every call has left, that nothing stays behind.
func (q *callQueue) checkEmpty() error {
	for _, c := range q.calls {
		if c.phase != callDone {
			return fmt.Errorf("%v never ended", c)
		}
	}
	s := q.slot
	if s.users != 1 || s.inFlight != 0 || s.exclusive || s.exclusiveWaiting != 0 {
		return fmt.Errorf("the slot leaked: users %d (want 1, this test), in flight %d, exclusive %t, waiting alone %d",
			s.users, s.inFlight, s.exclusive, s.exclusiveWaiting)
	}
	q.meter.leaveSlot(s)
	if n := len(q.tracker.activeRequests); n != 0 {
		return fmt.Errorf("%d slots remain after every call has left", n)
	}
	if state, err := q.tracker.State(queueAccount); err != nil || state.ReservedUnits != 0 {
		return fmt.Errorf("every call has left, but the ledger holds %+v, %v", state, err)
	}
	return nil
}

// runCallSchedule runs the schedule of one seed to its end and returns its
// trace, with the promise it broke, if any.
func runCallSchedule(t *testing.T, seed uint64) (trace string, err error) {
	synctest.Test(t, func(t *testing.T) {
		rng := rand.New(rand.NewPCG(seed, 0))
		limit := int64(100)
		if rng.IntN(10) == 0 {
			limit = 0 // no limit at all: no call runs alone
		}
		q := newCallQueue(t, limit)
		err = q.run(t, rng, 2+rng.IntN(7))
		trace = q.trace.String()
	})
	return trace, err
}

func (q *callQueue) run(t *testing.T, rng *rand.Rand, calls int) error {
	for {
		var live []*queuedCall
		for _, c := range q.calls {
			if c.phase != callDone {
				live = append(live, c)
			}
		}
		arrivals := calls - len(q.calls)
		if len(live) == 0 && arrivals == 0 {
			return q.checkEmpty()
		}
		var err error
		if pick := rng.IntN(len(live) + min(arrivals, 2)); pick >= len(live) {
			_, err = q.arrive(t, rng.IntN(3) > 0, 10+rng.Int64N(60))
		} else {
			err = q.advance(live[pick], rng)
		}
		if err != nil {
			return err
		}
	}
}

// advance applies a random event that can happen to c now, if any.
func (q *callQueue) advance(c *queuedCall, rng *rand.Rand) error {
	chance := rng.IntN(12)
	switch {
	case c.phase == callRunning:
		return q.end(c, rng.Int64N(25))
	case chance == 0 && !c.cancelled:
		return q.cancel(c)
	case c.phase == callAsked && chance < 4:
		return q.fail(c)
	case c.phase == callAsked:
		return q.decide(c)
	case c.phase == callDecided:
		return q.reply(c)
	}
	return nil // a waiting call waits for another
}

// Replay one seed with -run 'TestCallQueueKeepsItsPromises/seed=N$'.
func TestCallQueueKeepsItsPromises(t *testing.T) {
	for seed := range uint64(2000) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			if trace, err := runCallSchedule(t, seed); err != nil {
				t.Fatalf("seed %d: %v\nschedule (event | calls after it):\n%s", seed, err, trace)
			}
		})
		if t.Failed() {
			return // one schedule is enough to work from
		}
	}
}

func TestCallQueueSchedulesAreDeterministic(t *testing.T) {
	for seed := range uint64(200) {
		first, _ := runCallSchedule(t, seed)
		if again, _ := runCallSchedule(t, seed); again != first {
			t.Fatalf("seed %d gave two schedules:\n%s\n%s", seed, first, again)
		}
	}
}

// A call whose reservation fails leaves without running, so nothing else tells
// the calls that wait for it.
func TestFailedReservationWakesTheCallsThatWaitForIt(t *testing.T) {
	for name, leave := range map[string]func(*callQueue, *queuedCall) error{
		"store fails": func(q *callQueue, c *queuedCall) error {
			if err := q.fail(c); err != nil {
				return err
			}
			return q.reply(c)
		},
		"caller cancels": (*callQueue).cancel,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newCallQueue(t, 100)
				must := scripted(t, q)
				failing, err := q.arrive(t, true, 10)
				must(err)
				alone, err := q.arrive(t, false, 0)
				must(err)
				behind, err := q.arrive(t, true, 10)
				must(err)
				must(leave(q, failing))
				if failing.err == nil || alone.phase != callAsked || behind.phase != callWaiting {
					t.Fatalf("want the unbounded call admitted next and the bounded one behind it:\n%s", q.trace.String())
				}
				must(q.decide(alone))
				must(q.reply(alone))
				must(q.end(alone, 5))
				if behind.phase != callAsked {
					t.Fatalf("the bounded call was not admitted after the unbounded one:\n%s", q.trace.String())
				}
			})
		})
	}
}

// A call that was refused for lack of room waits for the call that holds it.
// When that call's reservation then fails, it is the only one left to wake it.
func TestFailedReservationWakesACallThatDidNotFit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newCallQueue(t, 100)
		must := scripted(t, q)
		tooLarge, err := q.arrive(t, true, 500)
		must(err)
		failing, err := q.arrive(t, true, 10)
		must(err)
		must(q.decide(tooLarge))
		must(q.reply(tooLarge)) // waits: the other call is in flight
		must(q.fail(failing))
		must(q.reply(failing))
		if tooLarge.phase != callAsked {
			t.Fatalf("the call that did not fit still waits:\n%s", q.trace.String())
		}
	})
}

// A reservation can be refused on what the ledger held before another call
// ended, and answered after it. The refused call retries, but an unbounded
// call now waits ahead of it, so it must wake that call before it waits too.
func TestRefusedReservationWakesTheUnboundedCallItRetriesBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newCallQueue(t, 100)
		must := scripted(t, q)
		holder, err := q.arrive(t, true, 60)
		must(err)
		must(q.decide(holder))
		must(q.reply(holder))
		refused, err := q.arrive(t, true, 60)
		must(err)
		must(q.decide(refused)) // does not fit beside the holder
		unbounded, err := q.arrive(t, false, 0)
		must(err)
		must(q.end(holder, 5))
		must(q.reply(refused))
		if unbounded.phase != callAsked || refused.phase != callWaiting {
			t.Fatalf("want the unbounded call admitted and the refused one behind it:\n%s", q.trace.String())
		}
	})
}

// A refused call must not wake itself: while another call holds the capacity
// it needs, it asks the ledger once and then waits.
func TestRefusedReservationIsNotRetriedUntilACallEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newCallQueue(t, 100)
		must := scripted(t, q)
		holder, err := q.arrive(t, true, 60)
		must(err)
		must(q.decide(holder))
		must(q.reply(holder))
		refused, err := q.arrive(t, true, 60)
		must(err)
		must(q.decide(refused))
		must(q.reply(refused))
		if refused.phase != callWaiting || refused.attempts != 1 {
			t.Fatalf("the refused call asked %d times:\n%s", refused.attempts, q.trace.String())
		}
		must(q.end(holder, 5))
		if refused.phase != callAsked {
			t.Fatalf("the refused call did not retry once the holder ended:\n%s", q.trace.String())
		}
	})
}

func scripted(t *testing.T, q *callQueue) func(error) {
	return func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%v\nschedule (event | calls after it):\n%s", err, q.trace.String())
		}
	}
}
