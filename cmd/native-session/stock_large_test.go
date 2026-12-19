package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// A conversation larger than any checkpoint can't be saved. A person who sees it
// coming types /new and a prompt, and the stop keeps that conversation. Once a
// stop has begun, input is paused, so nothing typed helps: the stop ends Codex
// and names the conversation, whose capture is refused.
func TestStockCodexConversationTooLargeToSave(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	for name, before := range map[string]bool{"/new before the stop": true, "/new during the stop": false} {
		t.Run(name, func(t *testing.T) {
			c := stockSessionOf(t, "codex", binary, respond{})
			root := testutil.PrivateDir(t)
			homes := []string{filepath.Join(root, "a", "home"), filepath.Join(root, "b", "home")}
			for _, home := range homes {
				if err := os.MkdirAll(home, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			v := c.visit(t, homes[0], "")
			c.turnOver(t, v, stockWord("ONE"))
			names, _ := filepath.Glob(filepath.Join(homes[0], c.journals))
			if len(names) != 1 {
				t.Fatalf("rollouts: %v", names)
			}
			const large = 4 << 20
			rows, err := os.ReadFile(names[0])
			if err != nil {
				t.Fatal(err)
			}
			// Codex holds the file open, so change it in place.
			first, rest, _ := strings.Cut(string(rows), "\n")
			filler := strings.Repeat(`{"timestamp":"2026-12-19T12:00:00.000Z","type":"event_msg",`+
				`"payload":{"type":"agent_reasoning","text":"`+strings.Repeat("x", 1000)+`"}}`+"\n", large/1000)
			rollout, err := os.OpenFile(names[0], os.O_WRONLY, 0)
			if err == nil {
				_, err = rollout.WriteString(first + "\n" + filler + rest)
				err = errors.Join(err, rollout.Close())
			}
			if err != nil {
				t.Fatal(err)
			}
			v.s.mu.Lock()
			v.s.config.RolloutMaxBytes = large
			v.s.mu.Unlock()
			if before {
				v.enter(t, "/new")
				c.turnOver(t, v, stockWord("TWO"))
				if kept := c.movesTo(t, v, homes[1]); strings.Contains(names[0], kept) {
					t.Fatalf("kept the large conversation %s", kept)
				}
				return
			}
			v.s.gate()
			if _, err := v.s.writeInput(nil, []byte("/new\r")); err == nil {
				t.Error("input reached Codex during a stop")
			}
			r := stopAsked(v.s)
			if r.State != harness.NativeStopped || r.ThreadID == "" || !strings.Contains(names[0], r.ThreadID) {
				t.Fatalf("stop: %+v", r)
			}
			if _, err = harness.CaptureCodexState(homes[0], r.ThreadID, large); !errors.Is(err, harness.ErrStateTooLarge) {
				t.Errorf("capture: %v", err)
			}
		})
	}
}
