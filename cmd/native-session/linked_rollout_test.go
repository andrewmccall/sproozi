package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// A link or a special file among Codex's rollouts can't be saved, and holds no stop
// of the conversation beside it: that one is kept, and the helper names the rest.
func TestALinkAmongCodexRolloutsHoldsNoStop(t *testing.T) {
	const other = "0badc0de-0000-4000-8000-000000000001"
	for name, plant := range map[string]func(t *testing.T, day string){
		"a linked rollout": func(t *testing.T, day string) {
			link := filepath.Join(day, "rollout-2026-12-19T13-00-00-"+other+".jsonl")
			if err := os.Symlink(filepath.Join(day, "elsewhere"), link); err != nil {
				t.Fatal(err)
			}
		},
		"a linked folder": func(t *testing.T, day string) {
			if err := os.Symlink(day, filepath.Join(filepath.Dir(day), "20")); err != nil {
				t.Fatal(err)
			}
		},
		"a pipe for a rollout": func(t *testing.T, day string) {
			if err := syscall.Mkfifo(filepath.Join(day, "rollout-2026-12-19T13-00-00-"+other+".jsonl"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			boundQuiesce(t, 10*time.Second)
			s := quitting(t, harness.NativeCodex)
			s.config.InstructionDigest, s.config.RolloutMaxBytes = digest(), 1<<20
			recordedHomes(t)
			writeThread(t, codexHome, selected, "", journal(""), time.Minute)
			s.launchID = selected
			plant(t, filepath.Join(codexHome, "sessions", "2026", "12", "19"))
			if r := stopAsked(s); r.State != harness.NativeStopped || r.ThreadID != selected || r.Error != "" {
				t.Fatalf("stop: %+v", r)
			}
		})
	}
}
