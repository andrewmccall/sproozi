package checkpoint

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A save with both bounds keeps what fits in its room and leaves out, as the plan for
// less room does, until its file fits too. It leaves out nothing when the file fits,
// and refuses only when even the least it keeps makes too large a file.
func TestASaveFitsBothItsRoomAndItsFile(t *testing.T) {
	t.Parallel()
	const unit = minFitStep
	random := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		// Items in the order the plan keeps them: what each holds, and what it packs to,
		// from text that packs to a tenth to a blob that packs to no less.
		floor, floorPacked := unit*random.Int64N(8), unit*random.Int64N(4)
		var held, packedTo []int64
		for range random.IntN(8) {
			n := unit * (1 + random.Int64N(64))
			held, packedTo = append(held, n), append(packedTo, n/(1+random.Int64N(10)))
		}
		room, packed := floor+unit*random.Int64N(256), unit*(1+random.Int64N(64))
		passes := 0
		// The plan keeps each item in turn while it fits, so that less room can keep more.
		pass := func(try int64) (int64, int64, error) {
			passes++
			if try < floor {
				return 0, 0, workspace.ErrByteLimit
			}
			used, size := floor, floorPacked
			for i, n := range held {
				if used+n <= try {
					used, size = used+n, size+packedTo[i]
				}
			}
			return used, size, nil
		}
		_, whole, _ := pass(room)
		passes = 0
		got, size, err := fitPacked(room, packed, pass)
		switch {
		case err != nil && floorPacked <= packed:
			t.Fatalf("room %d, file %d, floor %d/%d, %v/%v: refused a save whose least fits: %v",
				room, packed, floor, floorPacked, held, packedTo, err)
		case err != nil && !errors.Is(err, ErrStateRefused):
			t.Fatalf("a save too large for its file is not refused as one: %v", err)
		case err != nil:
		case got > room || size > packed:
			t.Fatalf("room %d, file %d: kept room %d in a file of %d", room, packed, got, size)
		case whole <= packed && got != room:
			t.Fatalf("room %d, file %d: left out what fits, as for room %d", room, packed, got)
		}
		if passes > 40 {
			t.Fatalf("room %d, file %d: %d passes", room, packed, passes)
		}
	}
}

// A pass that fails for another reason than room fails the save at once.
func TestAFailedPassIsTheSavesFailure(t *testing.T) {
	t.Parallel()
	failed := errors.New("the volume failed")
	passes := 0
	_, _, err := fitPacked(64<<20, 1<<20, func(int64) (int64, int64, error) {
		passes++
		if passes == 1 {
			return 64 << 20, 8 << 20, nil
		}
		return 0, 0, failed
	})
	if !errors.Is(err, failed) || passes != 2 {
		t.Fatalf("%d passes: %v", passes, err)
	}
}
