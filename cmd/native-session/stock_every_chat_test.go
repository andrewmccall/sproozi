package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Every client's stop keeps each chat of the session, also one whose last row a
// failed write cut short while the client stays open. Each can be continued with its
// own messages once the session is restored.
func TestStockClientsKeepEveryChat(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	for name, another := range map[string]string{"claude": "/clear", "codex": "/new", "copilot": "/new"} {
		binary, err := exec.LookPath(name)
		if err != nil {
			t.Logf("stock %s not installed", name)
			continue
		}
		for _, damaged := range []string{"no", "the other", "the open"} {
			t.Run(name+", "+damaged+" chat cut", func(t *testing.T) {
				c := stockSessionOf(t, name, binary, respond{})
				root := testutil.PrivateDir(t)
				home := filepath.Join(root, "home")
				if err := os.Mkdir(home, 0o700); err != nil {
					t.Fatal(err)
				}
				v := c.visit(t, home, "")
				c.turnOver(t, v, stockFirstPrompt)
				first := c.chatWith(t, home, stockFirstPrompt)
				v.enter(t, another)
				c.turnOver(t, v, stockThirdPrompt)
				open := c.chatWith(t, home, stockThirdPrompt)
				if first == open {
					t.Fatalf("%s began no other chat", another)
				}
				if file := map[string]string{"the other": first, "the open": open}[damaged]; file != "" {
					appendTo(t, file, stockCutRow)
				}
				r := stopAsked(v.s)
				if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" ||
					!strings.Contains(open, r.ThreadID) || r.ThreadID == "" {
					t.Fatalf("stop: %+v, want %s", r, open)
				}

				saved := c.save(t, home, r)
				for prompt, chat := range map[string]string{stockThirdPrompt: open, stockFirstPrompt: first} {
					next := c.visit(t, c.restore(t, saved), chatID(t, chat))
					c.turnOver(t, next, stockResumedPrompt)
					request := c.resumed()
					if !strings.Contains(request, prompt) || strings.Contains(request, "CUT_SHORT") {
						t.Errorf("the chat of %q was continued with %s", prompt, request)
					}
				}
			})
		}
	}
}

// Every client opens a chat with a row in it that is no JSON, as when it wrote its next
// row after one that a failed write cut short, and goes on with the other rows.
func TestStockClientsOpenAChatWithABrokenRow(t *testing.T) {
	boundQuiesce(t, 45*time.Second)
	for _, name := range []string{"claude", "codex", "copilot"} {
		binary, err := exec.LookPath(name)
		if err != nil {
			t.Logf("stock %s not installed", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := stockSessionOf(t, name, binary, respond{})
			home := filepath.Join(testutil.PrivateDir(t), "home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			v := c.visit(t, home, "")
			c.turnOver(t, v, stockFirstPrompt)
			if r := stopAsked(v.s); r.State != harness.NativeStopped {
				t.Fatalf("stop: %+v", r)
			}
			chat := c.chatWith(t, home, stockFirstPrompt)
			appendTo(t, chat, stockCutRow+`{"type":"another"}`+"\n")
			name, err := filepath.Rel(home, chat)
			if err != nil {
				t.Fatal(err)
			}
			next := filepath.Join(testutil.PrivateDir(t), "home")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(next, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(chat, filepath.Join(next, name)); err != nil {
				t.Fatal(err)
			}
			c.turnOver(t, c.visit(t, next, chatID(t, chat)), stockResumedPrompt)
			if request := c.resumed(); !strings.Contains(request, stockFirstPrompt) || strings.Contains(request, "CUT_SHORT") {
				t.Errorf("it was continued with %s", request)
			}
		})
	}
}

// stockCutRow is a row whose write failed half way.
const stockCutRow = `{"type":"user","message":{"role":"user","content":"CUT_SHORT`

// A Codex fork goes on from another chat's file, up to a place in it. It keeps that
// part when that file is the one that was cut, before or after the fork.
func TestStockCodexKeepsAForkOfACutChat(t *testing.T) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("stock Codex not installed")
	}
	boundQuiesce(t, 45*time.Second)
	for name, before := range map[string]bool{"cut before the fork": true, "cut after the fork": false} {
		t.Run(name, func(t *testing.T) {
			c := stockSessionOf(t, "codex", binary, respond{})
			home := filepath.Join(testutil.PrivateDir(t), "home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			v := c.visit(t, home, "")
			c.turnOver(t, v, stockFirstPrompt)
			base := c.chatWith(t, home, stockFirstPrompt)
			if before {
				appendTo(t, base, stockCutRow)
			}
			v.enter(t, "/fork")
			c.turnOver(t, v, stockThirdPrompt)
			fork := c.chatWith(t, home, stockThirdPrompt)
			if fork == base {
				t.Fatal("/fork began no other chat")
			}
			if !before {
				appendTo(t, base, stockCutRow)
			}
			if rows, err := os.ReadFile(fork); err == nil {
				first, _, _ := strings.Cut(string(rows), "\n")
				info, _ := os.Stat(base)
				t.Logf("the base has %d bytes; the fork has its part: %v; %s", info.Size(),
					strings.Contains(string(rows), stockFirstPrompt),
					regexp.MustCompile(`"history_base":[^}]*}`).FindString(first))
			}
			r := stopAsked(v.s)
			if r.State != harness.NativeStopped || r.Error != "" || r.ThreadID != chatID(t, fork) {
				t.Fatalf("stop: %+v, want %s", r, fork)
			}
			saved := c.save(t, home, r)
			for _, chat := range []string{fork, base} {
				c.turnOver(t, c.visit(t, c.restore(t, saved), chatID(t, chat)), stockResumedPrompt)
				request := c.resumed()
				if !strings.Contains(request, stockFirstPrompt) || strings.Contains(request, stockThirdPrompt) != (chat == fork) ||
					strings.Contains(request, "CUT_SHORT") {
					t.Errorf("%s was continued with %s", chat, request)
				}
			}
		})
	}
}

func appendTo(t *testing.T, name, text string) {
	t.Helper()
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(text)
	if err = errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
}

// save saves the whole session that stop r left, and nothing may be missing.
func (c stockSession) save(t *testing.T, home string, r response) []byte {
	t.Helper()
	var saved bytes.Buffer
	s, err := checkpoint.Capture(t.Context(), &saved,
		checkpoint.Selection{Harness: c.kind, Home: home, Workspace: workspace, Thread: r.ThreadID}, 64<<20)
	if err != nil || s.ThreadID != r.ThreadID || r.TurnID != "" && s.TurnID != r.TurnID ||
		s.LeftOut != nil || s.Unopened != nil {
		t.Fatalf("saved %+v (unopened %+v, left out %+v), %v; the stop said %+v", s, s.Unopened, s.LeftOut, err, r)
	}
	return saved.Bytes()
}

// restore is the client's home of a saved session that was restored.
func (c stockSession) restore(t *testing.T, saved []byte) string {
	t.Helper()
	session, err := checkpoint.NewReader(bytes.NewReader(saved), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	target := filepath.Join(testutil.PrivateDir(t), "session")
	directory, err := harness.NativeDirectory(c.kind)
	if err = errors.Join(err, session.Restore(t.Context(), c.kind, target, "")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(target, directory)
}

// chatWith is the journal under home that has text.
func (c stockSession) chatWith(t *testing.T, home, text string) string {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(home, c.journals))
	i := slices.IndexFunc(names, func(name string) bool {
		data, _ := os.ReadFile(name)
		return strings.Contains(string(data), text)
	})
	if i < 0 {
		t.Fatalf("no chat has %q", text)
	}
	return names[i]
}

var stockChatID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// chatID is the conversation of a client's journal.
func chatID(t *testing.T, journal string) string {
	t.Helper()
	id := stockChatID.FindString(filepath.Base(journal))
	if id == "" {
		id = stockChatID.FindString(filepath.Base(filepath.Dir(journal)))
	}
	if id == "" {
		t.Fatalf("no conversation in %s", journal)
	}
	return id
}
