package budget_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/budget"
	budgetkubernetes "github.com/andrewmccall/sproozi/internal/budget/kubernetes"
)

// FuzzLedger and FuzzKubernetesLedger run sequences of reservations,
// settlements, releases, forfeits, seals, lease expiries and limit changes
// against the memory ledger and the Kubernetes ledger store, and compare each
// with ledgerModel after every step, so both stores answer alike. Plain
// go test runs the scripts and random sequences below; make fuzz-budget
// searches for longer.
//
// ledgerModel is written from docs/guides/model-provider-auth.md
// ("Reservations and parallel calls" and "Gateway restarts") and the Ledger
// interface, not from the accounting code. It keeps one entry per call and no
// counters: usage is the sum of what the calls were charged, so a lost or
// doubled charge cannot hide in a total.
//
// Amounts stay below 2^41, far from where totals overflow. Operations run one
// at a time; TestBudgetConcurrentReservationsAreAtomic and the Kubernetes
// ledger's tests cover concurrent ones.

const fuzzAccount budget.AccountKey = "run/model.inference"

// maxPending is the documented number of calls an account can have pending.
const maxPending = 64

// amount is one value for units and one for cost.
type amount [2]int64

func (a amount) plus(b amount) amount { return amount{a[0] + b[0], a[1] + b[1]} }

type modelStatus int

const (
	modelPending modelStatus = iota
	modelSettled
	modelRecovered // its lease expired and was charged
)

// modelCall is one reservation the ledger granted.
type modelCall struct {
	limit    amount // in force when it reserved; 0 is no limit
	reserved amount
	recovery amount // charged if its lease expires
	expires  time.Time
	status   modelStatus
	charged  amount
}

// ledgerModel is what the documents say one account holds.
type ledgerModel struct {
	exists  bool
	calls   []*modelCall
	receipt *amount // set once sealed
}

func (m *ledgerModel) used() (total amount) {
	for _, c := range m.calls {
		total = total.plus(c.charged)
	}
	return total
}

func (m *ledgerModel) reserved() (total amount) {
	for _, c := range m.calls {
		if c.status == modelPending {
			total = total.plus(c.reserved)
		}
	}
	return total
}

func (m *ledgerModel) pending() (n int) {
	for _, c := range m.calls {
		if c.status == modelPending {
			n++
		}
	}
	return n
}

// recover charges every call whose lease has expired its recovery charge, at
// most its reservation where the budget has a limit. The next reservation or
// seal does this, or a sweep.
func (m *ledgerModel) recover(now time.Time) {
	for _, c := range m.calls {
		if c.status != modelPending || now.Unix() < c.expires.Unix() {
			continue
		}
		c.status, c.charged = modelRecovered, c.recovery
		for d := range c.charged {
			if c.limit[d] > 0 {
				c.charged[d] = min(c.charged[d], c.reserved[d])
			}
		}
	}
}

// outcome is how the ledger answers, as far as a caller can tell.
type outcome string

const (
	outcomeOK        outcome = "ok"
	outcomeExceeded  outcome = "exceeded"
	outcomeExhausted outcome = "exhausted"
	outcomeTooMany   outcome = "too many pending"
	outcomeRepeat    outcome = "already settled"
	outcomeRecovered outcome = "recovered"
	outcomeAbsent    outcome = "account absent"
	outcomeRefused   outcome = "refused"
)

func outcomeOf(err error) outcome {
	switch {
	case err == nil:
		return outcomeOK
	case errors.Is(err, budget.ErrUsageExceeded):
		return outcomeExceeded
	case budget.IsExhausted(err):
		return outcomeExhausted
	case errors.Is(err, budget.ErrTooManyPending):
		return outcomeTooMany
	case errors.Is(err, budget.ErrAlreadySettled):
		return outcomeRepeat
	case errors.Is(err, budget.ErrReservationRecovered):
		return outcomeRecovered
	case errors.Is(err, budget.ErrAccountNotFound):
		return outcomeAbsent
	}
	return outcomeRefused
}

// reserve answers a request for want, where 0 in a limited dimension asks for
// everything that remains.
func (m *ledgerModel) reserve(now time.Time, limit, want, recovery amount, expires time.Time, mustExist bool) outcome {
	m.recover(now)
	switch {
	case !m.exists && mustExist:
		return outcomeAbsent
	case m.receipt != nil:
		return outcomeRefused
	}
	held := m.used().plus(m.reserved())
	for d := range want {
		if limit[d] == 0 {
			continue
		}
		remaining := limit[d] - held[d]
		if remaining <= 0 || want[d] > remaining {
			return outcomeExhausted
		}
		if want[d] == 0 {
			want[d] = remaining
		}
	}
	if m.pending() >= maxPending {
		return outcomeTooMany
	}
	m.exists = true
	m.calls = append(m.calls, &modelCall{limit: limit, reserved: want, recovery: recovery, expires: expires})
	return outcomeOK
}

// settle charges what the provider reported. Usage within the reservation is
// charged as reported. Usage beyond it is charged
// min(used, max(budget - settled - otherReserved, reserved)), or only the
// reservation once the account is sealed.
func (m *ledgerModel) settle(c *modelCall, used amount) outcome {
	switch c.status {
	case modelSettled:
		return outcomeRepeat
	case modelRecovered:
		c.status = modelSettled // told once; a further repeat is like any other
		return outcomeRecovered
	}
	settled, others := m.used(), m.reserved()
	answer := outcomeOK
	var charged amount
	for d := range used {
		others[d] -= c.reserved[d]
		charged[d] = used[d]
		if used[d] <= c.reserved[d] || c.limit[d] == 0 && m.receipt == nil {
			continue
		}
		answer = outcomeExceeded
		room := c.reserved[d]
		if m.receipt == nil {
			room = max(room, c.limit[d]-settled[d]-others[d])
		}
		charged[d] = min(used[d], room)
	}
	c.status, c.charged = modelSettled, charged
	return answer
}

// seal fixes the receipt at everything used or reserved. A pending call
// without a limit in both dimensions has no finite bound, so it prevents that.
func (m *ledgerModel) seal(now time.Time) (amount, outcome) {
	m.recover(now)
	if !m.exists {
		return amount{}, outcomeRefused
	}
	if m.receipt == nil {
		for _, c := range m.calls {
			if c.status == modelPending && (c.limit[0] == 0 || c.limit[1] == 0) {
				return amount{}, outcomeRefused
			}
		}
		receipt := m.used().plus(m.reserved())
		m.receipt = &receipt
	}
	return *m.receipt, outcomeOK
}

// ledgerSubject is one ledger under test.
type ledgerSubject struct {
	name   string
	ledger budget.Ledger
	faults *storeFaults                // nil when its store cannot fail
	sweep  func(context.Context) error // nil when nothing sweeps it
}

// storeFaults makes the Kubernetes API misbehave on its next writes.
type storeFaults struct{ conflicts, lostReplies int }

var errReplyLost = errors.New("the API server's reply was lost")

func (f *storeFaults) update(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
	if f.conflicts > 0 {
		f.conflicts--
		return apierrors.NewConflict(schema.GroupResource{Resource: "budgetledgers"}, obj.GetName(), errors.New("stale"))
	}
	if err := c.Update(ctx, obj, opts...); err != nil {
		return err
	}
	if f.lostReplies > 0 {
		f.lostReplies--
		return errReplyLost
	}
	return nil
}

func memorySubject() *ledgerSubject {
	return &ledgerSubject{name: "memory", ledger: budget.NewMemoryLedger()}
}

func kubernetesSubject(scheme *runtime.Scheme) *ledgerSubject {
	faults := &storeFaults{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Update: faults.update}).Build()
	return &ledgerSubject{name: "kubernetes", ledger: budgetkubernetes.NewLedger(c, "ledger"), faults: faults,
		sweep: func(ctx context.Context) error {
			return budgetkubernetes.Sweep(ctx, c, "ledger", time.Now(), true)
		}}
}

// heldReservation pairs a granted reservation with its model.
type heldReservation struct {
	model   *modelCall
	settle  func(amount) error
	release func() error
	forfeit func() error
}

// ledgerRun is one sequence against one ledger. It runs in a synctest bubble,
// so leases expire on the bubble's clock.
type ledgerRun struct {
	*ledgerSubject
	ctx     context.Context
	wait    func(time.Duration) // advances the bubble's clock
	tracker *budget.Tracker
	model   ledgerModel
	limit   amount
	highest amount // the highest allowance so far; math.MaxInt64 once there was none
	held    []heldReservation
	last    budget.State
	receipt *budget.TrustedUsage // the first one the ledger gave
	trace   strings.Builder
}

func (r *ledgerRun) setLimit(limit amount) {
	r.limit = limit
	for d, value := range limit {
		if value == 0 {
			value = math.MaxInt64
		}
		r.highest[d] = max(r.highest[d], value)
	}
}

func (r *ledgerRun) limits() api.EndpointBudget {
	return api.EndpointBudget{MaxUnits: r.limit[0], MaxCostMicros: r.limit[1]}
}

// expect records a step and compares the ledger's answer with the model's.
func (r *ledgerRun) expect(step string, err error, want outcome) error {
	got := outcomeOf(err)
	fmt.Fprintf(&r.trace, "%s -> %s", step, got)
	defer r.trace.WriteByte('\n')
	if got != want {
		return fmt.Errorf("%s answered %q (%v), want %q", step, got, err, want)
	}
	return r.check()
}

// check compares the account with the model, then holds it to the promises
// directly, so each is checked even where the model shares a mistake.
func (r *ledgerRun) check() error {
	state, err := r.ledger.State(r.ctx, fuzzAccount)
	if !r.model.exists {
		if !errors.Is(err, budget.ErrAccountNotFound) {
			return fmt.Errorf("an account nothing created reads as %+v, %v", state, err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(&r.trace, "  used %d/%d reserved %d/%d", state.UnitsUsed, state.CostMicros, state.ReservedUnits, state.ReservedCostMicros)
	used, reserved := amount{state.UnitsUsed, state.CostMicros}, amount{state.ReservedUnits, state.ReservedCostMicros}
	before := amount{r.last.UnitsUsed, r.last.CostMicros}
	r.last = state
	for d, dimension := range []string{"units", "cost"} {
		held := used[d] + reserved[d]
		switch {
		case held > r.highest[d]:
			return fmt.Errorf("%s: used %d plus reserved %d pass the allowance of %d", dimension, used[d], reserved[d], r.highest[d])
		case used[d] < before[d]:
			return fmt.Errorf("%s: settled usage was refunded from %d to %d", dimension, before[d], used[d])
		case r.receipt != nil && held > (amount{r.receipt.Units, r.receipt.CostMicros})[d]:
			return fmt.Errorf("%s: used %d plus reserved %d pass the sealed receipt %+v", dimension, used[d], reserved[d], *r.receipt)
		}
	}
	if used != r.model.used() || reserved != r.model.reserved() {
		return fmt.Errorf("the ledger holds used %v reserved %v, want used %v reserved %v", used, reserved, r.model.used(), r.model.reserved())
	}
	// Asking again for the receipt settles expired leases, so ask only when
	// none is expired and the sequence stays as written.
	if r.receipt != nil && !r.leaseExpired() {
		if again, err := r.ledger.Seal(r.ctx, fuzzAccount); err != nil || again != *r.receipt {
			return fmt.Errorf("the sealed receipt changed from %+v to %+v, %v", *r.receipt, again, err)
		}
	}
	return nil
}

func (r *ledgerRun) leaseExpired() bool {
	for _, c := range r.model.calls {
		if c.status == modelPending && time.Now().Unix() >= c.expires.Unix() {
			return true
		}
	}
	return false
}

// reserveModelCall reserves as a model call does, with its own recovery charge.
func (r *ledgerRun) reserveModelCall(want, recovery amount, ttl time.Duration) error {
	expires := time.Now().Add(ttl)
	reservation, err := r.ledger.Reserve(r.ctx, fuzzAccount, budget.UsageReservation{
		MaxUnits: r.limit[0], MaxCostMicros: r.limit[1], Units: want[0], CostMicros: want[1],
		Recovery: &budget.Recovery{ExpiresAt: expires, Units: recovery[0], CostMicros: recovery[1], Model: true}})
	answer := r.model.reserve(time.Now(), r.limit, want, recovery, expires, false)
	if err == nil && answer == outcomeOK {
		settle := func(used amount) error {
			return r.ledger.Settle(r.ctx, reservation, budget.TrustedUsage{Units: used[0], CostMicros: used[1]})
		}
		c := r.model.calls[len(r.model.calls)-1]
		r.held = append(r.held, heldReservation{model: c, settle: settle,
			release: func() error { return r.ledger.Release(r.ctx, reservation) },
			forfeit: func() error { return settle(c.forfeit()) }})
	}
	return r.expect(fmt.Sprintf("reserve %v of %v for %v, recovery %v", want, r.limit, ttl, recovery), err, answer)
}

// reserveRequest reserves as a GitHub, package or MCP request does: its lease
// expires 5 minutes after the request's deadline and charges all it reserved.
func (r *ledgerRun) reserveRequest(want amount, deadline time.Duration, mustExist bool) error {
	ctx, cancel := context.WithTimeout(r.ctx, deadline)
	defer cancel()
	meter := r.tracker.Meter(string(fuzzAccount), r.limits())
	if mustExist {
		meter = r.tracker.InitializedMeter(string(fuzzAccount), r.limits())
	}
	expires := time.Now().Add(deadline + 5*time.Minute)
	reservation, err := meter.Reserve(ctx, want[0], want[1])
	answer := r.model.reserve(time.Now(), r.limit, want, amount{}, expires, mustExist)
	if err == nil && answer == outcomeOK {
		c := r.model.calls[len(r.model.calls)-1]
		c.recovery = c.reserved
		r.held = append(r.held, heldReservation{model: c, release: reservation.Release, forfeit: reservation.Forfeit,
			settle: func(used amount) error { return reservation.Settle(used[0], used[1]) }})
	}
	return r.expect(fmt.Sprintf("reserve %v of %v for a request of %v", want, r.limit, deadline), err, answer)
}

// forfeit is what an unverifiable call is charged: its whole reservation, in
// each dimension that has a limit.
func (c *modelCall) forfeit() (charge amount) {
	for d := range charge {
		if c.limit[d] > 0 {
			charge[d] = c.reserved[d]
		}
	}
	return charge
}

// finish settles, releases or forfeits call i. With lostReply, the store
// saves the settlement but its reply is lost, and the gateway tries again.
func (r *ledgerRun) finish(kind string, i int, used amount, lostReply bool) error {
	held := r.held[i]
	act := func() error { return held.settle(used) }
	switch kind {
	case "release":
		used, act = amount{}, held.release
	case "forfeit":
		used, act = held.model.forfeit(), held.forfeit
	}
	step := fmt.Sprintf("%s call %d at %v", kind, i, used)
	if lostReply && r.faults != nil && held.model.status == modelPending {
		r.faults.lostReplies = 1
		if err := act(); !errors.Is(err, errReplyLost) {
			return fmt.Errorf("%s with a lost reply answered %v", step, err)
		}
		// The charge is saved, so the retry must find nothing left to settle.
		r.model.settle(held.model, used)
		held.model.status = modelRecovered
		step += " again after a lost reply"
	}
	err := act()
	return r.expect(step, err, r.model.settle(held.model, used))
}

func (r *ledgerRun) seal() error {
	receipt, err := r.ledger.Seal(r.ctx, fuzzAccount)
	want, answer := r.model.seal(time.Now())
	if err == nil && answer == outcomeOK {
		if got := (amount{receipt.Units, receipt.CostMicros}); got != want {
			return fmt.Errorf("the sealed receipt is %v, want %v", got, want)
		}
		if r.receipt == nil {
			r.receipt = &receipt
		}
	}
	return r.expect("seal", err, answer)
}

func (r *ledgerRun) initialize() error {
	err := r.tracker.Initialize(string(fuzzAccount))
	answer := outcomeOK
	if r.model.receipt != nil {
		answer = outcomeRefused
	}
	r.model.exists = true
	return r.expect("initialize", err, answer)
}

func (r *ledgerRun) sweepExpired() error {
	if r.sweep == nil {
		return nil
	}
	err := r.sweep(r.ctx)
	r.model.recover(time.Now())
	return r.expect("sweep", err, outcomeOK)
}

// A sequence is bytes: two for the first limits, then one per operation,
// each followed by its arguments. Missing bytes read as 0.
const (
	opReserveModel = iota
	opReserveRequest
	opSettle
	opRelease
	opForfeit
	opSeal
	opWait
	opLimit
	opInitialize
	opSweep
	opConflict
	opInvalid
	opCount
)

const maxOperations = 160

var (
	fuzzLimits  = []int64{0, 100, 1000, 1 << 40}
	fuzzAmounts = []int64{0, 1, 5, 10, 25, 40, 60, 90, 100, 101, 250, 500, 999, 1000, 1001, 1 << 39}
	fuzzWaits   = []time.Duration{time.Second, time.Minute, 5 * time.Minute, 6 * time.Minute, time.Hour}
)

type sequence struct{ data []byte }

func (s *sequence) next() int {
	if len(s.data) == 0 {
		return 0
	}
	b := s.data[0]
	s.data = s.data[1:]
	return int(b)
}

func (s *sequence) amount() amount {
	b := s.next()
	return amount{fuzzAmounts[b%16], fuzzAmounts[b/16]}
}

func (s *sequence) limit() amount {
	b := s.next()
	return amount{fuzzLimits[b%4], fuzzLimits[b/4%4]}
}

func (s *sequence) wait() time.Duration { return fuzzWaits[s.next()%len(fuzzWaits)] }

func (r *ledgerRun) run(data []byte) error {
	in := &sequence{data: data}
	r.setLimit(in.limit())
	for range maxOperations {
		if len(in.data) == 0 {
			break
		}
		if err := r.operate(in); err != nil {
			return err
		}
	}
	// No reservation is held for good: past the last expiry, the next
	// reservation or seal settles every call that was never heard of again.
	r.wait(2 * time.Hour)
	if err := r.seal(); err != nil {
		return err
	}
	if r.last.ReservedUnits != 0 || r.last.ReservedCostMicros != 0 {
		return fmt.Errorf("every lease has expired, but %+v is still reserved", r.last)
	}
	return nil
}

func (r *ledgerRun) operate(in *sequence) error {
	switch op := in.next() % opCount; op {
	case opReserveModel:
		return r.reserveModelCall(in.amount(), in.amount(), in.wait())
	case opReserveRequest:
		mode := in.next()
		return r.reserveRequest(in.amount(), in.wait(), mode%2 == 1)
	case opSettle, opRelease, opForfeit:
		if len(r.held) == 0 {
			return nil
		}
		pick := in.next()
		i, lostReply := pick%128%len(r.held), pick >= 128
		if op == opSettle {
			return r.finish("settle", i, in.amount(), lostReply)
		}
		return r.finish(map[int]string{opRelease: "release", opForfeit: "forfeit"}[op], i, amount{}, lostReply)
	case opSeal:
		return r.seal()
	case opWait:
		wait := in.wait()
		fmt.Fprintf(&r.trace, "wait %v\n", wait)
		r.wait(wait)
	case opLimit:
		r.setLimit(in.limit())
		fmt.Fprintf(&r.trace, "limit %v\n", r.limit)
	case opInitialize:
		return r.initialize()
	case opSweep:
		return r.sweepExpired()
	case opConflict:
		if r.faults != nil {
			r.faults.conflicts = 1 + in.next()%2
		}
	case opInvalid: // usage no provider can report frees nothing
		if len(r.held) > 0 {
			held := r.held[in.next()%len(r.held)]
			if held.model.status == modelPending {
				return r.expect("settle at negative usage", held.settle(amount{-1, 0}), outcomeRefused)
			}
		}
	}
	return nil
}

// check runs one sequence against one ledger, in the caller's synctest bubble.
func (s *ledgerSubject) check(t *testing.T, data []byte, wait func(time.Duration)) {
	r := &ledgerRun{ledgerSubject: s, ctx: t.Context(), wait: wait, tracker: budget.NewTrackerWithLedger(s.ledger)}
	if err := r.run(data); err != nil {
		t.Fatalf("%s ledger: %v\nsequence (units/cost):\n%s", s.name, err, r.trace.String())
	}
}

// The seed corpus: one script per rule, spelled with the encoders below, and
// random sequences for breadth. Put a sequence that failed here as a script.

func index[T comparable](values []T, value T) byte {
	for i, v := range values {
		if v == value {
			return byte(i)
		}
	}
	panic(fmt.Sprintf("%v is not one of %v", value, values))
}

func encodeAmount(units, cost int64) byte {
	return index(fuzzAmounts, units) + 16*index(fuzzAmounts, cost)
}
func encodeLimit(units, cost int64) byte { return index(fuzzLimits, units) + 4*index(fuzzLimits, cost) }

func script(units, cost int64, operations ...[]byte) []byte {
	data := []byte{encodeLimit(units, cost)}
	for _, operation := range operations {
		data = append(data, operation...)
	}
	return data
}

func modelCallOp(units, cost, recoverUnits, recoverCost int64, ttl time.Duration) []byte {
	return []byte{opReserveModel, encodeAmount(units, cost), encodeAmount(recoverUnits, recoverCost), index(fuzzWaits, ttl)}
}

func requestOp(units, cost int64, deadline time.Duration) []byte {
	return []byte{opReserveRequest, 0, encodeAmount(units, cost), index(fuzzWaits, deadline)}
}

func settleOp(call byte, units, cost int64) []byte {
	return []byte{opSettle, call, encodeAmount(units, cost)}
}

func waitOp(d time.Duration) []byte { return []byte{opWait, index(fuzzWaits, d)} }

// replyLost, added to a call's number, loses the reply to its settlement.
const replyLost = 128

func ledgerScripts() map[string][]byte {
	manyCalls := script(1000, 1000)
	for range maxPending + 1 {
		manyCalls = append(manyCalls, modelCallOp(1, 1, 1, 1, time.Minute)...)
	}
	manyCalls = append(append(manyCalls, opRelease, 0), modelCallOp(1, 1, 1, 1, time.Minute)...)
	return map[string][]byte{
		"parallel calls, one above its reservation": script(1000, 1000, modelCallOp(250, 250, 0, 0, time.Hour),
			modelCallOp(500, 500, 0, 0, time.Hour), settleOp(0, 1001, 1001), settleOp(1, 100, 100), modelCallOp(0, 0, 0, 0, time.Hour)),
		"an unbounded call holds what remains": script(100, 1000, modelCallOp(40, 250, 0, 0, time.Hour),
			modelCallOp(0, 0, 0, 0, time.Hour), modelCallOp(1, 1, 0, 0, time.Hour), settleOp(1, 5, 5), modelCallOp(40, 40, 0, 0, time.Hour)),
		"an abandoned model call is charged its estimate": script(1000, 1000, modelCallOp(250, 250, 60, 500, time.Minute),
			waitOp(time.Minute), modelCallOp(1001, 0, 0, 0, time.Hour), settleOp(0, 5, 5)),
		"an abandoned request is charged in full": script(100, 0, requestOp(25, 10, time.Minute), waitOp(6*time.Minute),
			requestOp(100, 0, time.Minute), settleOp(0, 0, 0)),
		"a lease keeps its reservation until it expires": script(100, 100, modelCallOp(60, 60, 60, 60, 5*time.Minute),
			waitOp(time.Minute), modelCallOp(60, 60, 0, 0, time.Hour), settleOp(0, 25, 25)),
		"settlements after a seal": script(1000, 1000, modelCallOp(100, 100, 0, 0, time.Hour), modelCallOp(250, 250, 0, 0, time.Hour),
			modelCallOp(40, 40, 0, 0, time.Hour), []byte{opSeal}, settleOp(0, 500, 60), []byte{opRelease, 1}, []byte{opForfeit, 2},
			[]byte{opSeal}, modelCallOp(1, 1, 0, 0, time.Hour), []byte{opInitialize}),
		"a lease that expires after the seal": script(1000, 1000, modelCallOp(250, 250, 40, 1000, time.Minute), []byte{opSeal},
			waitOp(5*time.Minute), []byte{opSweep}, []byte{opSeal}, settleOp(0, 10, 10)),
		"a seal waits for a call without a limit": script(1000, 0, modelCallOp(10, 10, 5, 5, time.Minute), []byte{opSeal},
			waitOp(time.Minute), []byte{opSeal}),
		"every repeat": script(1000, 1000, modelCallOp(100, 100, 0, 0, time.Hour), settleOp(0, 60, 60), settleOp(0, 60, 60),
			[]byte{opRelease, 0}, []byte{opForfeit, 0}, []byte{opSeal}, []byte{opSeal}),
		"lost replies and conflicts": script(1000, 1000, modelCallOp(100, 100, 0, 0, time.Hour), settleOp(replyLost, 60, 60),
			modelCallOp(100, 100, 0, 0, time.Hour), []byte{opConflict, 1}, []byte{opForfeit, replyLost + 1},
			modelCallOp(100, 100, 25, 25, time.Second), waitOp(time.Second), []byte{opConflict, 1}, []byte{opSeal}),
		"lowered and lifted limits": script(1000, 1000, modelCallOp(500, 500, 0, 0, time.Hour), []byte{opLimit, encodeLimit(100, 100)},
			modelCallOp(1, 1, 0, 0, time.Hour), settleOp(0, 1001, 1001), modelCallOp(1, 1, 0, 0, time.Hour),
			[]byte{opLimit, encodeLimit(0, 0)}, modelCallOp(500, 500, 0, 0, time.Hour), settleOp(1, 1<<39, 1<<39)),
		"an account that does not exist": script(100, 100, []byte{opSeal}, modelCallOp(101, 0, 0, 0, time.Hour),
			[]byte{opReserveRequest, 1, encodeAmount(1, 0), 0}, []byte{opInitialize}, []byte{opReserveRequest, 1, encodeAmount(1, 0), 0}),
		"refused usage keeps the reservation": script(100, 100, modelCallOp(60, 60, 0, 0, time.Hour), []byte{opInvalid, 0},
			modelCallOp(60, 60, 0, 0, time.Hour), settleOp(0, 5, 5)),
		"as many pending calls as fit": manyCalls,
	}
}

// addSequences adds the scripts and n random sequences to the seed corpus.
func addSequences(f *testing.F, n int) {
	for _, data := range ledgerScripts() {
		f.Add(data)
	}
	rng := rand.New(rand.NewPCG(1, 0))
	for range n {
		data := make([]byte, 20+rng.IntN(140))
		for i := range data {
			data[i] = byte(rng.Uint32())
		}
		f.Add(data)
	}
}

func discardLogs(f *testing.F) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	f.Cleanup(func() { slog.SetDefault(previous) })
}

func FuzzLedger(f *testing.F) {
	discardLogs(f)
	addSequences(f, 300)
	f.Fuzz(func(t *testing.T, data []byte) {
		synctest.Test(t, func(t *testing.T) { memorySubject().check(t, data, time.Sleep) })
	})
}

// FuzzKubernetesLedger runs the same sequences through the Kubernetes store
// and a fake API server that also conflicts and loses replies. It is far
// slower, so FuzzLedger is the one to run for long.
func FuzzKubernetesLedger(f *testing.F) {
	discardLogs(f)
	addSequences(f, 60)
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		synctest.Test(t, func(t *testing.T) { kubernetesSubject(scheme).check(t, data, time.Sleep) })
	})
}
