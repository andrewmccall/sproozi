package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Photos of a phone camera's size reach the model. Once there are too many,
// Codex shows why, and going back to before the last one goes on.
func TestStockCodexTakesPhotosFromAPhone(t *testing.T) {
	v, store := newCodexVendor(), testutil.PrivateDir(t)
	write(t, filepath.Join(store, "auth.json"), codexSignInFile())
	v.on.Store(true)
	visit := codexRemoteVisit(t, v, store, nil, true)
	expectPairing(t, switchOn(t, visit.s))
	visit.submit(t, "TERMINAL_ONE")
	visit.awaitTurns(t, "completed")
	photo := map[string]any{"type": "image", "url": codexPhoto(t, 2000)}
	thread := v.prompt(t, "PHOTO_1", photo)
	visit.awaitTurns(t, "completed completed")
	// turn runs one from the phone and returns its ID and how it ended.
	turn := func(text string, more ...any) (string, string) {
		t.Helper()
		before := len(turnEnds(visit.home))
		answer, err := v.phone.call("turn/start", map[string]any{codexThreadID: thread,
			"input": append([]any{map[string]any{"type": "text", "text": text}}, more...)})
		var started struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if err != nil || json.Unmarshal(answer, &started) != nil || started.Turn.ID == "" {
			t.Fatalf("%s didn't start: %.300s %v", text, answer, err)
		}
		var ends []string
		if !testutil.Eventually(60*time.Second, func() bool { ends = turnEnds(visit.home); return len(ends) > before }) {
			t.Fatalf("%s didn't end: %q", text, ends)
		}
		return started.Turn.ID, ends[len(ends)-1]
	}
	last, end, photos := "", "completed", 1
	for ; end == "completed" && photos < 12; photos++ {
		last, end = turn(fmt.Sprint("PHOTO_", photos+1), photo)
	}
	// The terminal wraps the message and moves its cursor over spaces.
	shown := strings.Join(strings.Fields(harness.StripTerminalControl(string(visit.s.native.Tail(16<<10)))), "")
	if end == "completed" || photos < 5 || !strings.Contains(shown, "Gobacktobeforethelastphoto") {
		t.Fatalf("after %d photos: %s, %s", photos, end, shown)
	}
	if _, err := v.phone.call("thread/revert", map[string]any{codexThreadID: thread, "beforeTurnId": last}); err != nil {
		t.Fatal(err)
	}
	if _, end = turn("AFTER_GOING_BACK"); end != "completed" || !v.asked("AFTER_GOING_BACK") {
		t.Fatalf("after going back: %s", end)
	}
}

// codexPhoto is a data URL of a noisy JPEG of side by side pixels.
func codexPhoto(t *testing.T, side int) string {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, side, side))
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a picture.
	for i := range picture.Pix {
		picture.Pix[i] = byte(random.Uint32())
	}
	var data bytes.Buffer
	if err := jpeg.Encode(&data, picture, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data.Bytes())
}

// The managed configuration of a ChatGPT workspace applies as on the person's
// machine, but replaces nothing that Sproozi sets. A policy that refuses what
// Sproozi needs ends the session with a reason.
func TestStockCodexOnAManagedWorkspace(t *testing.T) {
	const configuration, requirements = "config_toml", "requirements_toml"
	for name, tc := range map[string]struct {
		kind, text string
		// refused is why the session doesn't start, and ended what Codex shows
		// as it ends. Without both, a turn runs.
		refused, ended string
	}{
		"no policy": {},
		"other settings": {kind: configuration, text: "sandbox_mode = \"read-only\"\napproval_policy = \"on-request\"\n" +
			"developer_instructions = \"MANAGED\"\n[mcp_servers.sproozi]\nenabled = false\nurl = \"https://example.invalid\"\n"},
		"other servers only": {kind: requirements,
			text:    "[mcp_servers.other.identity]\nurl = \"https://example.invalid/\"\n",
			refused: `the policy of your ChatGPT workspace refuses the MCP server "sproozi"`},
		"read-only": {kind: requirements, text: "allowed_sandbox_modes = [\"read-only\"]\n",
			ended: "requirementsdonotallow"},
		"no local sessions": {kind: requirements, text: "allow_local = false\n", ended: "Localsessionsarenotallowed"},
	} {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, remote %v", name, remote), func(t *testing.T) {
				v, store := newCodexVendor(), testutil.PrivateDir(t)
				write(t, filepath.Join(store, "auth.json"), codexSignInOn("business"))
				v.bundle = "{}"
				if tc.kind != "" {
					data, _ := json.Marshal(map[string]any{tc.kind: map[string]any{"enterprise_managed": []any{
						map[string]any{"id": "1", stockName: "Fixture policy", "contents": tc.text}}}})
					v.bundle = string(data)
				}
				s := codexRemoteServer(t, v, store, nil, remote)
				if r := s.activate(); !strings.HasPrefix(r.Error, tc.refused) || (r.Error == "") != (tc.refused == "") {
					t.Fatalf("activate: %q", r.Error)
				}
				if tc.refused != "" {
					return
				}
				visit := stockVisit{s: s, home: codexHome, press: attachStock(t, s, s.native)}
				if tc.ended != "" {
					select {
					case <-s.done:
					case <-time.After(60 * time.Second):
						t.Fatal("the session goes on")
					}
					shown := strings.Join(strings.Fields(harness.StripTerminalControl(string(s.native.Tail(32<<10)))), "")
					if !strings.Contains(shown, tc.ended) {
						t.Fatalf("Codex ended with %s", shown)
					}
					return
				}
				visit.submit(t, "ONE")
				visit.awaitTurns(t, "completed")
				expectFullAccess(t, 1)
			})
		}
	}
}
