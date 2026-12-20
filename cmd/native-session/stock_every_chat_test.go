package main

import (
	"bytes"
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
	const cut = `{"type":"user","message":{"role":"user","content":"CUT_SHORT`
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
					journal, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
					if err != nil {
						t.Fatal(err)
					}
					_, err = journal.WriteString(cut)
					if closeErr := journal.Close(); err != nil || closeErr != nil {
						t.Fatal(err, closeErr)
					}
				}
				r := stopAsked(v.s)
				if r.State != harness.NativeStopped || r.Error != "" || r.Waiting != "" || !strings.Contains(open, r.ThreadID) || r.ThreadID == "" {
					t.Fatalf("stop: %+v, want %s", r, open)
				}

				var saved bytes.Buffer
				s, err := checkpoint.Capture(t.Context(), &saved,
					checkpoint.Selection{Harness: c.kind, Home: home, Workspace: workspace, Thread: r.ThreadID}, 64<<20)
				if err != nil || s.ThreadID != r.ThreadID || s.TurnID != r.TurnID || s.LeftOut != nil || s.Unopened != nil {
					t.Fatalf("saved %+v, %v", s, err)
				}
				directory, err := harness.NativeDirectory(c.kind)
				if err != nil {
					t.Fatal(err)
				}
				for prompt, chat := range map[string]string{stockThirdPrompt: open, stockFirstPrompt: first} {
					session, err := checkpoint.NewReader(bytes.NewReader(saved.Bytes()), 64<<20)
					if err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(testutil.PrivateDir(t), "session")
					err = session.Restore(t.Context(), c.kind, target, "")
					session.Close()
					if err != nil {
						t.Fatal(err)
					}
					next := c.visit(t, filepath.Join(target, directory), chatID(t, chat))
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
