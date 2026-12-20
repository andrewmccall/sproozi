package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Codex reads its requirements at every launch, so each launch leaves the file
// it needs and no other.
func TestCodexRequirementsFollowTheLaunch(t *testing.T) {
	for name, tc := range map[string]struct {
		thread, remote string
		want           bool
	}{
		"a new conversation":               {"", "", false},
		"a new one for remote control":     {"", codexRemoteName, true},
		"a resumed one":                    {selected, "", true},
		"a resumed one for remote control": {selected, codexRemoteName, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := codexRequirements
			t.Cleanup(func() { codexRequirements = path })
			codexRequirements = filepath.Join(testutil.PrivateDir(t), "requirements.toml")
			if err := os.WriteFile(codexRequirements, []byte("stale"), 0400); err != nil {
				t.Fatal(err)
			}
			c := config{Harness: harness.NativeCodex, Instructions: instructions, InstructionDigest: digest(),
				RemoteName: tc.remote, RolloutMaxBytes: 1 << 20}
			if err := installCodexRequirements(c, tc.thread); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(codexRequirements)
			if !tc.want {
				if !os.IsNotExist(err) {
					t.Fatalf("kept %q, %v", data, err)
				}
				return
			}
			info, statErr := os.Stat(codexRequirements)
			if err != nil || statErr != nil || info.Mode().Perm() != 0400 ||
				!bytes.Equal(data, harness.CodexRequirements(instructions)) {
				t.Fatalf("wrote %q %v, %v %v", data, info, err, statErr)
			}
		})
	}
}
