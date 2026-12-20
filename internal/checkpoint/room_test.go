package checkpoint_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil/interrupted"
)

// A chat too large for any room is left out, and costs the workspace nothing: no
// room is kept for it, whether it is the open chat or another.
func TestAChatThatCanNeverFitTakesNoRoom(t *testing.T) {
	t.Parallel()
	const other = "0b000000-0000-4000-8000-00000000000b"
	for name, open := range map[string]bool{"the open chat": true, "another chat": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := interrupted.New(t, harness.NativeCodex)
			chat := s.Journal
			if !open {
				chat = filepath.Join(filepath.Dir(s.Journal), "rollout-2026-03-01T10-00-00-"+other+".jsonl")
				meta := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cli_version":"0.178.0","cwd":%q}}`+"\n",
					other, s.Workspace)
				if err := os.WriteFile(chat, []byte(meta), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Sparse: it takes its size on no disk.
			if err := os.Truncate(chat, 1<<30); err != nil {
				t.Fatal(err)
			}
			sum, err := checkpoint.Capture(t.Context(), new(bytes.Buffer), checkpoint.Selection{Harness: s.Kind,
				Home: s.Home, Workspace: s.Workspace, Thread: interrupted.Thread}, 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			if sum.Omitted != nil {
				t.Errorf("the workspace lost %+v", *sum.Omitted)
			}
			if sum.LeftOut == nil || !slices.ContainsFunc(sum.LeftOut.Listed, func(f checkpoint.LeftOutFile) bool {
				return f.Bytes == 1<<30
			}) {
				t.Errorf("the large chat is not named: %+v", sum.LeftOut)
			}
			if !open && sum.LeftOut.Count != 1 {
				t.Errorf("more than the large chat was left out: %+v", *sum.LeftOut)
			}
		})
	}
}
