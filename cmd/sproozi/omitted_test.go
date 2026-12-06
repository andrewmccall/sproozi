package main

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// stop, status and resume list what the session's checkpoint left out, with
// untrusted paths quoted so that no control character reaches the terminal,
// and count the entries past the list.
func TestSessionOutputListsWhatTheCheckpointLeftOut(t *testing.T) {
	s := home.Status{ID: "0f0e0d0c-0000-4000-8000-000000000000", Phase: "retained", Omitted: &workspace.Omissions{
		Count: 3, Listed: []workspace.Omission{
			{Path: "vendor-src", Reason: "a nested Git repository"},
			{Path: "evil\x1b]0;title\x07\u202e", Reason: "a symbolic link\x1b[2J"},
		}}}
	for _, action := range []string{cmdStop, cmdStatus, cmdResume} {
		text := statusText(action, s, false)
		for _, want := range []string{
			"Left out   3 workspace entries its checkpoint cannot hold, which resume does not restore",
			`           "vendor-src": a nested Git repository`,
			`           "evil\x1b]0;title\a\u202e": a symbolic link?[2J`,
			"           and 1 more",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s output lacks %q:\n%s", action, want, text)
			}
		}
		if strings.ContainsAny(text, "\x1b\x07\u202e") {
			t.Errorf("%s output holds a control character: %q", action, text)
		}
	}
	s.Omitted = nil
	if text := statusText(cmdStop, s, false); strings.Contains(text, "Left out") {
		t.Fatalf("stop that left nothing out: %s", text)
	}
}
