package workspace

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// What the plan keeps fits, and each thing it leaves out lets in one before it that
// would not fit otherwise: nothing is kept out for what is left out anyway.
func TestARoomPlanLeavesOutOnlyForWhatItKeeps(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(1, 2))
	size := func() int64 { return random.Int64N(64) }
	for range 20000 {
		r := room{limit: random.Int64N(256), floor: random.Int64N(32), open: size(), history: size()}
		for range random.IntN(5) {
			r.files = append(r.files, size())
		}
		slices.SortFunc(r.files, func(a, b int64) int { return int(b - a) })
		for range random.IntN(5) {
			r.others = append(r.others, size())
		}
		p := r.plan()
		left := r.limit - r.floor
		if p.open {
			left -= r.open
		} else if r.open > 0 && r.open <= r.limit-r.floor {
			t.Fatalf("%+v: the open chat fits but was left out", r)
		}
		kept := r.files[p.leftOut:]
		for _, f := range kept {
			left -= f
		}
		if p.leftOut > 0 && left >= 0 && r.files[p.leftOut-1] <= left {
			t.Fatalf("%+v: a file was left out that fits beside what is kept", r)
		}
		if len(kept) > 0 && left < 0 {
			t.Fatalf("%+v: the files kept don't fit", r)
		}
		switch {
		case p.history && r.history > left:
			t.Fatalf("%+v: the history was kept without room", r)
		case p.history && fitting(r.others, left-r.history) < fitting(r.others, left):
			t.Fatalf("%+v: the history was kept where it keeps out a chat", r)
		case !p.history && r.history <= left && fitting(r.others, left-r.history) == fitting(r.others, left):
			t.Fatalf("%+v: the history was left out for nothing", r)
		}
	}
}

// The reviewers' examples: the history goes only when that lets a chat in.
func TestARoomPlanKeepsTheHistoryForAChatThatCanNeverFit(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	for name, test := range map[string]struct {
		r       room
		history bool
		leftOut int
	}{
		"a subagent's log of 600 MiB": {room{limit: 512 * mib, history: 5 * mib, files: []int64{100 * mib},
			others: []int64{600 * mib}}, true, 0},
		"an open chat of 1 GiB": {room{limit: 64 * mib, open: 1024 * mib, history: 1 * mib, files: []int64{mib}}, true, 0},
		"another chat of 1 GiB": {room{limit: 64 * mib, history: 1 * mib, files: []int64{mib},
			others: []int64{1024 * mib}}, true, 0},
		"a chat that only fits without the history": {room{limit: 64 * mib, history: 8 * mib, files: []int64{mib},
			others: []int64{60 * mib}}, false, 0},
		"an open chat that needs a file's room": {room{limit: 64 * mib, open: 40 * mib, history: 1 * mib,
			files: []int64{30 * mib, mib}}, true, 1},
	} {
		if p := test.r.plan(); p.history != test.history || p.leftOut != test.leftOut {
			t.Errorf("%s: planned %+v", name, p)
		}
	}
}
