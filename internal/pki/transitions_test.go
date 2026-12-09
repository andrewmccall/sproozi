package pki

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil/lifecycletest"
)

// The rotation record's table passes the checks every lifecycle table
// shares (ADR 0058). It has no deadline and no terminal phase: single is
// where it rests. Apply and admit need a record's structure, not only its
// phase, so TestTheStoreMovesOnlyByTheTable drives every move through the
// store instead. Guards transitions in transitions.go.
func TestTransitionTable(t *testing.T) {
	lifecycletest.Check(t, lifecycletest.Table[Phase, event]{
		Name:    "certificate rotation",
		States:  Phases,
		Initial: []Phase{phaseNone, phaseRefused},
		Moves:   transitions,
		Settled: []Phase{PhaseSingle},
	})
}

// Beyond those checks: only initialize starts from no record, a refused
// record is left only by replace, to single, and from every phase every
// other phase is reachable, so none waits on anything but an event.
func TestEveryPhaseIsReachableAndHasAnExit(t *testing.T) {
	for ev, rows := range transitions {
		for from, to := range rows {
			if from == phaseNone && ev != evInitialize {
				t.Errorf("%s starts from no record", ev)
			}
			if from == phaseRefused && (ev != evReplace || to != PhaseSingle) {
				t.Errorf("%s leaves a refused record", ev)
			}
		}
	}
	reach := func(start Phase) map[Phase]bool {
		seen := map[Phase]bool{start: true}
		for queue := []Phase{start}; len(queue) > 0; queue = queue[1:] {
			for _, rows := range transitions {
				if to, ok := rows[queue[0]]; ok && !seen[to] {
					seen[to] = true
					queue = append(queue, to)
				}
			}
		}
		return seen
	}
	if transitions[evReplace][phaseRefused] != PhaseSingle {
		t.Error("replace does not leave a refused record")
	}
	for _, start := range append([]Phase{phaseNone, phaseRefused}, Phases...) {
		seen := reach(start)
		for _, p := range Phases {
			if !seen[p] {
				t.Errorf("%q cannot reach %q", start, p)
			}
		}
	}
}

// phaseStates are a store state in each phase.
var phaseStates = map[Phase]string{PhaseSingle: stSingle, PhasePrepared: stPrepared, PhaseSwitched: stSwitched}

// eventOperations runs each event through the store as its callers do.
var eventOperations = map[event]func(s *Store) error{
	evInitialize: func(s *Store) error { return s.Initialize(testNames) },
	evPrepare:    func(s *Store) error { return s.PrepareRotation() },
	evSwitch:     func(s *Store) error { return s.SwitchRotation(true) },
	evRollback:   func(s *Store) error { return s.RollbackRotation() },
	evRetire:     func(s *Store) error { return s.RetireRotation(true) },
	evReplace:    func(s *Store) error { return s.ReplaceCA() },
}

// Every declared move, run through the store, commits the phase the table
// declares; every undeclared one is refused by apply, which leaves the
// record as it was, and by the store, which writes nothing.
func TestTheStoreMovesOnlyByTheTable(t *testing.T) {
	roots := buildStates(t)
	for ev, op := range eventOperations {
		for _, from := range append([]Phase{phaseNone}, Phases...) {
			name := stEmpty
			if from != phaseNone {
				name = phaseStates[from]
			}
			root := copyStore(t, filepath.Join(roots[name], "pki"))
			s := outcomeStore(t, root)
			before, _ := s.load()
			to, declared := transitions[ev][from]
			if !declared {
				st := before.clone()
				if err := st.apply(ev, &Generation{ID: len(st.Generations) + 1}, outcomeStart); err == nil {
					t.Errorf("apply %s from %q was accepted", ev, from)
				}
				if !reflect.DeepEqual(st, before) {
					t.Errorf("refused apply %s from %q changed the record", ev, from)
				}
			}
			startDescription := describeStore(root, leafOf(root))
			err := op(s)
			if !declared {
				if err == nil {
					t.Errorf("%s from %q was accepted", ev, from)
				}
				if got := describeStore(root, leafOf(root)); got != startDescription {
					t.Errorf("refused %s from %q changed the store:\n got %s\nwant %s", ev, from, got, startDescription)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s from %q: %v", ev, from, err)
				continue
			}
			after, err := s.State()
			if err != nil || after.Phase() != to {
				t.Errorf("%s from %q committed %q (%v), want %q", ev, from, after.Phase(), err, to)
			}
		}
	}
}
