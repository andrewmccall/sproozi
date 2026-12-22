package home

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/google/uuid"
)

func errPacked() error { return fmt.Errorf("capture: %w", checkpoint.ErrPackedTooLarge) }

// A run's starting workspace is bounded as a save is: what it holds by the volume, and
// only its packed file by maxCheckpointBytes. Each refusal names the setting that
// bounds it and a value that setting can reach.
func TestStartBoundsItsWorkspaceAsASaveDoes(t *testing.T) {
	t.Parallel()
	text := bytes.Repeat([]byte("a line of text that packs very small\n"), (20<<20)/37)
	random := make([]byte, 2<<20)
	_, _ = rand.Read(random)
	for name, tc := range map[string]struct {
		file           []byte
		volume, packed int64
		want, not      string
	}{
		"packs into its file": {text, 64 << 20, 1 << 20, "", ""},
		"packs past its file": {random, 64 << 20, 1 << 20, "local.maxCheckpointBytes is 1.0 MiB: raise it", ""},
		"past the largest file": {random, 64 << 20, MaxCheckpointBytes, "most a saved session's file can be",
			"raise it"},
		"more than the volume": {text, 16 << 20, 1 << 20, "local.volumeBytes is 16.0 MiB", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, _, repo := testService(t)
			if err := os.WriteFile(filepath.Join(repo, "big.bin"), tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			s.config.Local.VolumeBytes, s.config.Local.MaxCheckpointBytes = tc.volume, tc.packed
			s.stacks[0].config.VolumeBytes, s.stacks[0].config.MaxCheckpointBytes = tc.volume, tc.packed
			if tc.packed == MaxCheckpointBytes {
				// The largest file bound: what the refusal says, without packing 64 MiB.
				problem := workspaceProblem(repo, errPacked(), s.stacks[0].config)
				if !strings.Contains(problem, tc.want) || strings.Contains(problem, tc.not) {
					t.Fatalf("advice: %s", problem)
				}
				return
			}
			_, err := s.Start(t.Context(), uuid.NewString(), uuid.NewString(), repo, "", nil, nil)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("a workspace that fits both: %v", err)
			case tc.want != "" && (!errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("refusal: %v", err)
			}
		})
	}
}
