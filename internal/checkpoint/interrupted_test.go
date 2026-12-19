package checkpoint_test

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// What a deadline interrupts is kept whatever the managed harness: the
// conversation up to the interruption, byte for byte, with its last turn
// marked, through restore. An ordinary stop still refuses the same state, and
// after a resume accepts that turn alone.
func TestEveryManagedKindKeepsAnInterruptedTurn(t *testing.T) {
	const limit = 8 << 20
	for _, kind := range harness.ManagedKinds() {
		t.Run(string(kind), func(t *testing.T) {
			s := interrupted.New(t, kind, "Approved")
			take := func(home, workspace string, unended harness.UnendedTurn) ([]byte, checkpoint.Metadata, error) {
				return checkpoint.CaptureInterrupted(t.Context(), kind, home, workspace, interrupted.Thread, unended, nil, limit)
			}
			for _, unended := range []harness.UnendedTurn{"", "another-turn"} {
				if _, _, err := take(s.Home, s.Workspace, unended); !errors.Is(err, checkpoint.ErrStateRefused) {
					t.Fatalf("unended turn %q: an ordinary stop captured a running turn: %v", unended, err)
				}
			}
			data, meta, err := take(s.Home, s.Workspace, harness.AnyTurn)
			if err != nil {
				t.Fatal(err)
			}
			interrupted.CheckCheckpoint(t, data, "after", true)
			target := filepath.Join(testutil.PrivateDir(t), "placement")
			if restored, err := checkpoint.Restore(t.Context(), data, target, limit); err != nil || restored != meta {
				t.Fatalf("restore: %+v %v", restored, err)
			}
			if target, err = filepath.EvalSymlinks(target); err != nil {
				t.Fatal(err)
			}
			directory, _ := harness.NativeDirectory(kind)
			home, workspace := filepath.Join(target, directory), filepath.Join(target, "workspace")
			want, _ := os.ReadFile(s.Journal)
			// Claude Code's path encodes the workspace; find the one journal.
			var got []byte
			_ = filepath.WalkDir(home, func(name string, e os.DirEntry, _ error) error {
				if !e.IsDir() {
					got, _ = os.ReadFile(name)
				}
				return nil
			})
			if string(got) != string(want) {
				t.Fatalf("the restored journal differs:\n%s", got)
			}
			// Resumed and stopped without a new turn.
			turn, err := checkpoint.UnendedTurn(data, limit)
			if err != nil || turn == "" {
				t.Fatalf("interrupted turn %q: %v", turn, err)
			}
			if again, _, err := take(home, workspace, turn); err != nil {
				t.Fatalf("stop after a resume without a turn: %v", err)
			} else {
				interrupted.CheckCheckpoint(t, again, "after", true)
			}
			if _, _, err = take(home, workspace, ""); !errors.Is(err, checkpoint.ErrStateRefused) {
				t.Fatalf("a stop that names no interrupted turn: %v", err)
			}
		})
	}
}

// A conversation that cannot be read leaves the files, with the conversation
// as last saved.
func TestFilesReplaceTheWorkspaceOfACheckpoint(t *testing.T) {
	s := interrupted.New(t, harness.NativeClaude, "Approved")
	files, err := checkpoint.CaptureFiles(t.Context(), s.Workspace, nil, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := checkpoint.WithFiles(s.Start, files, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	interrupted.CheckCheckpoint(t, data, "after", false)
	large := make([]byte, 64<<10)
	_, _ = rand.Read(large)
	s.Write(t, string(large))
	if files, err = checkpoint.CaptureFiles(t.Context(), s.Workspace, nil, 8<<20); err != nil {
		t.Fatal(err)
	}
	if _, _, err = checkpoint.WithFiles(s.Start, files, int64(len(s.Start))); !errors.Is(err, checkpoint.ErrStateRefused) {
		t.Fatalf("over the bound: %v", err)
	}
}
