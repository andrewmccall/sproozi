package main

import (
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Beside the app server the terminal is only one of its clients. The stop's keys
// quit it whatever the person left on its screen, they start no turn, and the
// app server ends with it.
func TestStockCodexQuitsUnderRemoteControlWhateverIsOnItsScreen(t *testing.T) {
	for name, left := range map[string][]string{
		"nothing":     nil,
		"shell draft": {"!", pasted("echo STOCK_SHELL")},
		"draft":       {pasted("one\ntwo\nthree")},
		"menu":        {"/model", "\r"},
		"transcript":  {"\x14"},
	} {
		t.Run(name, func(t *testing.T) {
			v, store := newCodexVendor(), testutil.PrivateDir(t)
			write(t, store+"/auth.json", codexSignInFile())
			v.on.Store(true)
			visit := codexRemoteVisit(t, v, store, nil, true)
			expectPairing(t, switchOn(t, visit.s))
			visit.submit(t, "TERMINAL_ONE")
			visit.awaitTurns(t, "completed")
			thread := v.prompt(t, "PHONE_TWO")
			visit.awaitTurns(t, "completed completed")
			for _, part := range left {
				waitQuiet(t, visit.s.native)
				visit.press(part)
			}
			waitQuiet(t, visit.s.native)
			boundQuiesce(t, 15*time.Second)
			r := stopAsked(visit.s)
			if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != thread || r.Exit == nil ||
				r.Exit.Reason != string(nativepty.NativeExit) || r.Exit.Code != 0 {
				t.Fatalf("stop: %+v, exit %+v", r, r.Exit)
			}
			if !gone(visit.s.companion) {
				t.Error("the app server outlived the stop")
			}
			if ends := turnEnds(visit.home); len(ends) != 2 {
				t.Errorf("the stop's keys started a turn: %q", ends)
			}
		})
	}
}
