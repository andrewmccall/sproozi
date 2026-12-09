// Package lifecycletest checks a lifecycle record's declared (from, event) →
// to table (ADR 0058) for the mistakes such tables have repeated: a state
// nothing reaches, a state with no way out, a terminal state that can be
// left, a state the deadline strands (ADR 0060), a deadline column that
// disagrees with what starts work, and an apply or admit function that
// accepts an event the table does not list.
//
// Each record keeps its own table and its own apply function, as ADR 0058
// decides; only tests import this package. Every table in the module must be
// passed to Check from a test in its own package: TestEveryLifecycleTableIsChecked
// finds the tables by their shape and fails naming any that is not.
package lifecycletest

import (
	"cmp"
	"fmt"
	"slices"
)

// T is the part of *testing.T that Check uses.
type T interface {
	Helper()
	Errorf(format string, args ...any)
}

// When is the deadline an admission is checked against.
type When int

const (
	// Before: the record's deadline has not passed.
	Before When = iota
	// Past: the record's deadline has passed.
	Past
	// NoDeadline: the record has no deadline (ADR 0056).
	NoDeadline
)

func (w When) String() string {
	return [...]string{"before the deadline", "past the deadline", "without a deadline"}[w]
}

// Table is one lifecycle record's declared table, as its package's test
// describes it to Check.
type Table[S, E comparable] struct {
	// Name names the record in every failure, such as "docker placement".
	Name string
	// States is the record's closed vocabulary.
	States []S
	// Initial are the states a record is in before any event: the state
	// before it is created, or the states a process starts in. They need
	// not be in States.
	Initial []S
	// Moves is the table: for each event, each state it may happen in and
	// the state it leads to.
	Moves map[E]map[S]S
	// Terminal are the states nothing leaves. Every other state of States
	// has a move to another state.
	Terminal []S
	// Settled are the other states a record may rest in for good, with
	// nothing running and nothing left to finish, such as the execution
	// journal's idle. From every state a terminal or settled state is
	// reachable.
	Settled []S
	// Deadline is the table's deadline column, or nil for a record no
	// deadline applies to.
	Deadline *Deadline[S, E]
	// Apply applies ev to a record in from and returns the state the record
	// is in afterwards. A refusal returns an error and leaves the record in
	// from. Nil when the record's apply cannot run on a state alone; a test
	// of the package must then drive every declared and undeclared move
	// through its operations.
	Apply func(from S, ev E) (S, error)
	// Admit runs the record's admission of ev in from, with its deadline
	// as when says. Nil when the record has no admission step.
	Admit func(from S, ev E, when When) error
}

// Deadline is a table's deadline column.
type Deadline[S, E comparable] struct {
	// RefusedAfter is the column: whether the table refuses ev once the
	// deadline has passed.
	RefusedAfter func(ev E) bool
	// StartsWork are the events that start or extend work. Exactly these
	// are refused after the deadline (ADR 0058, rule 5); the list is
	// written apart from the table so that a new row's column is chosen,
	// not defaulted.
	StartsWork []E
	// NotAnExit reports a move that does not count as a way out once the
	// deadline has passed, although the deadline does not refuse it: one
	// that discards the work the record keeps, such as a cancellation, or
	// one the record cannot rely on in from. Nil when every move the
	// deadline does not refuse counts.
	NotAnExit func(from S, ev E) bool
}

// Rows returns a table whose rows carry more than their moves, such as
// map[event]rule, as moves alone. to returns a row's moves.
func Rows[E comparable, R any, S comparable](table map[E]R, to func(R) map[S]S) map[E]map[S]S {
	moves := make(map[E]map[S]S, len(table))
	for ev, row := range table {
		moves[ev] = to(row)
	}
	return moves
}

// Check reports every way the table breaks the rules ADR 0058 and ADR 0060
// set for a lifecycle record.
func Check[S, E comparable](t T, table Table[S, E]) {
	t.Helper()
	c := checker[S, E]{t: t, Table: table}
	c.vocabulary()
	c.reachable()
	c.terminal()
	c.settles()
	if table.Deadline != nil {
		c.deadline()
	}
	if table.Apply != nil {
		c.apply()
	}
	if table.Admit != nil {
		c.admit()
	}
}

type checker[S, E comparable] struct {
	t T
	Table[S, E]
}

func (c checker[S, E]) errorf(format string, args ...any) {
	c.t.Helper()
	c.t.Errorf("%s: "+format, append([]any{c.Name}, args...)...)
}

// sorted returns s in a stable order, so failures read the same each run.
func sorted[V comparable](s []V) []V {
	s = slices.Clone(s)
	slices.SortFunc(s, func(a, b V) int { return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return slices.Compact(s)
}

func keys[K comparable, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return sorted(out)
}

func (c checker[S, E]) events() []E { return keys(c.Moves) }

// all is every state a record can be in: Initial and States.
func (c checker[S, E]) all() []S { return sorted(append(slices.Clone(c.Initial), c.States...)) }

// reach is every state reachable from start through moves take allows.
func (c checker[S, E]) reach(start []S, take func(from S, ev E) bool) map[S]bool {
	reached := map[S]bool{}
	queue := slices.Clone(start)
	for _, s := range start {
		reached[s] = true
	}
	for ; len(queue) > 0; queue = queue[1:] {
		from := queue[0]
		for _, ev := range c.events() {
			to, ok := c.Moves[ev][from]
			if ok && !reached[to] && take(from, ev) {
				reached[to] = true
				queue = append(queue, to)
			}
		}
	}
	return reached
}

// vocabulary: every move starts in a known state and leads to one of
// States, and Terminal and Settled are states of States that do not
// overlap.
func (c checker[S, E]) vocabulary() {
	c.t.Helper()
	for _, ev := range c.events() {
		for _, from := range keys(c.Moves[ev]) {
			to := c.Moves[ev][from]
			if !slices.Contains(c.all(), from) {
				c.errorf("event %v moves from %q, which is not one of its states", ev, from)
			}
			if !slices.Contains(c.States, to) {
				c.errorf("event %v moves %q to %q, which is not one of its states", ev, from, to)
			}
		}
	}
	for _, s := range c.Terminal {
		if !slices.Contains(c.States, s) {
			c.errorf("terminal state %q is not one of its states", s)
		}
		if slices.Contains(c.Settled, s) {
			c.errorf("state %q is listed as both terminal and settled", s)
		}
	}
	for _, s := range c.Settled {
		if !slices.Contains(c.States, s) {
			c.errorf("settled state %q is not one of its states", s)
		}
	}
	if len(c.Terminal)+len(c.Settled) == 0 {
		c.errorf("no terminal or settled state: a record has nowhere to rest")
	}
}

// reachable: every state can be reached from an initial state.
func (c checker[S, E]) reachable() {
	c.t.Helper()
	reached := c.reach(c.Initial, func(S, E) bool { return true })
	for _, s := range sorted(c.States) {
		if !reached[s] {
			c.errorf("state %q cannot be reached from %q: add the move that leads to it, or remove it", s, c.Initial)
		}
	}
}

// waysOn are the moves that leave from for another state.
func (c checker[S, E]) waysOn(from S) []string {
	var out []string
	for _, ev := range c.events() {
		if to, ok := c.Moves[ev][from]; ok && to != from {
			out = append(out, fmt.Sprintf("%v → %v", ev, to))
		}
	}
	return out
}

// terminal: exactly the terminal states have no move to another state.
func (c checker[S, E]) terminal() {
	c.t.Helper()
	for _, s := range sorted(c.States) {
		ways := c.waysOn(s)
		switch terminal := slices.Contains(c.Terminal, s); {
		case terminal && len(ways) > 0:
			c.errorf("terminal state %q can be left (%v): nothing may leave a terminal state", s, ways)
		case !terminal && len(ways) == 0:
			c.errorf("state %q has no way out and is not declared terminal", s)
		}
	}
}

// settles: from every state the record can come to rest.
func (c checker[S, E]) settles() {
	c.t.Helper()
	rest := append(slices.Clone(c.Terminal), c.Settled...)
	for _, s := range c.all() {
		reached := c.reach([]S{s}, func(S, E) bool { return true })
		if !slices.ContainsFunc(rest, func(r S) bool { return reached[r] }) {
			c.errorf("state %q never comes to rest: no terminal or settled state %q is reachable from it", s, rest)
		}
	}
}

// usable reports a move that is still a way out once the deadline has
// passed.
func (c checker[S, E]) usable(from S, ev E) bool {
	d := c.Deadline
	return !d.RefusedAfter(ev) && (d.NotAnExit == nil || !d.NotAnExit(from, ev))
}

// deadline: the column refuses exactly the events that start work, and no
// state waits on the deadline to end (ADR 0060): every state but a
// terminal one has a way out the deadline does not refuse, and comes to
// rest through such moves alone.
func (c checker[S, E]) deadline() {
	c.t.Helper()
	for _, ev := range c.events() {
		if refused, starts := c.Deadline.RefusedAfter(ev), slices.Contains(c.Deadline.StartsWork, ev); refused != starts {
			c.errorf("event %v: refused after the deadline is %v, but it %s work", ev, refused,
				map[bool]string{true: "starts", false: "does not start"}[starts])
		}
	}
	rest := append(slices.Clone(c.Terminal), c.Settled...)
	for _, s := range sorted(c.States) {
		if slices.Contains(c.Terminal, s) {
			continue
		}
		exit := false
		for _, ev := range c.events() {
			if to, ok := c.Moves[ev][s]; ok && to != s && c.usable(s, ev) {
				exit = true
			}
		}
		if !exit {
			c.errorf("state %q has no way out once the deadline has passed (ADR 0060): add a move the deadline "+
				"does not refuse", s)
			continue
		}
		reached := c.reach([]S{s}, c.usable)
		if !slices.ContainsFunc(rest, func(r S) bool { return reached[r] }) {
			c.errorf("state %q cannot come to rest once the deadline has passed (ADR 0060): no terminal or settled "+
				"state %q is reachable through moves the deadline does not refuse", s, rest)
		}
	}
}

// apply: the record's apply makes every declared move and refuses every
// other, leaving the record where it was.
func (c checker[S, E]) apply() {
	c.t.Helper()
	for _, ev := range c.events() {
		for _, from := range c.all() {
			to, declared := c.Moves[ev][from]
			got, err := c.Apply(from, ev)
			switch {
			case declared && (err != nil || got != to):
				c.errorf("apply %v in %q: %q, %v; the table declares %q", ev, from, got, err, to)
			case !declared && (err == nil || got != from):
				c.errorf("apply %v in %q, which the table does not declare: %q, %v; it must refuse and leave %q",
					ev, from, got, err, from)
			}
		}
	}
}

// admit: the record's admit accepts every declared move, refuses a move
// the deadline refuses once it has passed, and refuses every undeclared one.
func (c checker[S, E]) admit() {
	c.t.Helper()
	for _, ev := range c.events() {
		for _, from := range c.all() {
			if _, declared := c.Moves[ev][from]; !declared {
				if err := c.Admit(from, ev, Before); err == nil {
					c.errorf("admit %v in %q, which the table does not declare: admitted", ev, from)
				}
				continue
			}
			whens := []When{Before}
			if c.Deadline != nil {
				whens = append(whens, Past, NoDeadline)
			}
			for _, when := range whens {
				err := c.Admit(from, ev, when)
				refuse := when == Past && c.Deadline.RefusedAfter(ev)
				if (err != nil) != refuse {
					c.errorf("admit %v in %q %s: %v; want refused = %v", ev, from, when, err, refuse)
				}
			}
		}
	}
}
