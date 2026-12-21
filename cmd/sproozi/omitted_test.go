package main

import (
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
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

// They also name the chat that can't be opened again, with its file, and each chat
// that was not saved, by how it began. All of that is the agent's text.
func TestSessionOutputNamesTheChatsThatWereNotSaved(t *testing.T) {
	const file = "projects/-workspace/0badc0de-0000-4000-8000-000000000001.jsonl"
	info := &checkpoint.Metadata{OnlyOpen: true, Unopened: &checkpoint.LeftOutFile{
		Title: "Fix the login\x1b[2J", Path: file, Reason: "it is damaged"},
		LeftOut: &checkpoint.LeftOut{Count: 3, Listed: []checkpoint.LeftOutFile{
			{Chat: "0badc0de-0000-4000-8000-000000000002", Title: "Write the\u202e docs",
				Path: "a.jsonl", Bytes: 3 << 20, Reason: "it does not fit"},
			{Chat: "0badc0de-0000-4000-8000-000000000003", Path: "b/photo.png", Bytes: 10, Reason: "it could not be read\x07"},
		}}}
	for _, action := range []string{cmdStop, cmdStatus, cmdResume} {
		text := statusText(action, home.Status{ID: remoteTestID, Phase: "retained", CheckpointInfo: info}, false)
		for _, want := range []string{
			`resume opens a new chat, as the one that was open, "Fix the login?[2J", can't be opened again: it is damaged`,
			`Its file is kept as it is, below the agent's home: "` + file + `"`,
			"Not saved  any other chat than the one saved, as an earlier release's agent image saved it: " +
				"that image keeps one chat, which after /clear or /new may not be the one that was open",
			"Not saved  3 chat files, which resume does not restore",
			`           "Write the? docs" (3.0 MiB): it does not fit`,
			`           "0badc0de-0000-4000-8000-000000000003" (1 KiB): it could not be read? ("b/photo.png")`,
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
}
