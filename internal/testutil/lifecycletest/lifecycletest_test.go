package lifecycletest

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
)

// recorder keeps what Check reports.
type recorder struct{ failures []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

// sample is a small record: none → open → closing → closed, with cancel
// from open and closing, and a deadline that refuses open.
func sample() Table[string, string] {
	moves := map[string]map[string]string{
		"open":   {"": "open"},
		"close":  {"open": "closing"},
		"closed": {"closing": "closed"},
		"cancel": {"open": "cancelled", "closing": "cancelled"},
	}
	return Table[string, string]{
		Name:     "sample",
		States:   []string{"open", "closing", "closed", "cancelled"},
		Initial:  []string{""},
		Moves:    moves,
		Terminal: []string{"closed", "cancelled"},
		Deadline: &Deadline[string, string]{
			RefusedAfter: func(ev string) bool { return ev == "open" },
			StartsWork:   []string{"open"},
		},
		Apply: func(from, ev string) (string, error) {
			if to, ok := moves[ev][from]; ok {
				return to, nil
			}
			return from, errors.New("refused")
		},
		Admit: func(from, ev string, when When) error {
			if _, ok := moves[ev][from]; !ok {
				return errors.New("refused")
			}
			if when == Past && ev == "open" {
				return errors.New("past the deadline")
			}
			return nil
		},
	}
}

// edit returns sample with its moves changed by change; Apply and Admit
// follow the changed moves.
func edit(change func(moves map[string]map[string]string)) Table[string, string] {
	tb := sample()
	moves := map[string]map[string]string{}
	for ev, rows := range tb.Moves {
		moves[ev] = maps.Clone(rows)
	}
	change(moves)
	tb.Moves = moves
	tb.Apply = func(from, ev string) (string, error) {
		if to, ok := moves[ev][from]; ok {
			return to, nil
		}
		return from, errors.New("refused")
	}
	tb.Admit = func(from, ev string, when When) error {
		if _, ok := moves[ev][from]; !ok {
			return errors.New("refused")
		}
		if when == Past && tb.Deadline.RefusedAfter(ev) {
			return errors.New("past the deadline")
		}
		return nil
	}
	return tb
}

// Each check reports the mistake it is for, naming the state or event, and
// a table that makes none passes.
func TestCheckReportsEachMistake(t *testing.T) {
	r := &recorder{}
	Check(r, sample())
	if len(r.failures) != 0 {
		t.Fatalf("a sound table failed: %q", r.failures)
	}
	for _, tc := range []struct {
		name  string
		table func() Table[string, string]
		want  string
	}{
		{"unknown state", func() Table[string, string] {
			return edit(func(m map[string]map[string]string) { m["close"]["open"] = "shut" })
		}, `moves "open" to "shut", which is not one of its states`},
		{"unreachable state", func() Table[string, string] {
			return edit(func(m map[string]map[string]string) { delete(m, "close") })
		}, `state "closing" cannot be reached`},
		// afacfe26: Stop accepted a preparation-aborting record.
		{"terminal state left", func() Table[string, string] {
			return edit(func(m map[string]map[string]string) { m["close"]["cancelled"] = "closing" })
		}, `terminal state "cancelled" can be left ([close → closing])`},
		{"dead end", func() Table[string, string] {
			return edit(func(m map[string]map[string]string) {
				delete(m, "closed")
				m["cancel"] = map[string]string{"open": "cancelled"}
			})
		}, `state "closing" has no way out and is not declared terminal`},
		{"never rests", func() Table[string, string] {
			return edit(func(m map[string]map[string]string) {
				m["closed"] = map[string]string{"closing": "open"}
				m["cancel"] = map[string]string{}
			})
		}, `state "open" never comes to rest`},
		{"deadline column defaulted", func() Table[string, string] {
			tb := sample()
			tb.Deadline.StartsWork = []string{"open", "close"}
			return tb
		}, `event close: refused after the deadline is false, but it starts work`},
		// acc1df03 and 3ea7e5fb: preparing and activating had no exit
		// once the deadline refused prepared and activated.
		{"stranded by the deadline", func() Table[string, string] {
			tb := sample()
			tb.Deadline.NotAnExit = func(_, ev string) bool { return ev == "cancel" || ev == "closed" }
			return tb
		}, `state "closing" has no way out once the deadline has passed`},
		{"apply accepts an undeclared move", func() Table[string, string] {
			tb := sample()
			tb.Apply = func(string, string) (string, error) { return "closed", nil }
			return tb
		}, `apply close in "closed", which the table does not declare`},
		{"admit ignores the deadline", func() Table[string, string] {
			tb := sample()
			tb.Admit = func(string, string, When) error { return nil }
			return tb
		}, `admit open in "" past the deadline: <nil>; want refused = true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recorder{}
			Check(r, tc.table())
			found := false
			for _, f := range r.failures {
				found = found || strings.Contains(f, tc.want)
			}
			if !found {
				t.Fatalf("no failure says %q; got %q", tc.want, r.failures)
			}
		})
	}
}
