package main

import (
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
)

// signalled passes each write on.
type signalled chan string

func (s signalled) Write(data []byte) (int, error) {
	s <- string(data)
	return len(data), nil
}

// While the save tries again, a waiting stop shows what status shows, and doesn't
// suggest cancel, which discards everything; while it waits for a turn, it does.
func TestAWaitingStopShowsTheSavesProgress(t *testing.T) {
	previous, poll := stopNoticeAfter, stopPoll
	stopNoticeAfter, stopPoll = time.Millisecond, time.Millisecond
	t.Cleanup(func() { stopNoticeAfter, stopPoll = previous, poll })
	saving := checkpoint.Saving + ": try 2, as the one before failed; at most 7m52s more before it saves what it can"
	for name, test := range map[string]struct{ waiting, want, never string }{
		"a save that tries again": {saving, "Session 4215d7d1 is still stopping: " + saving + "\n", "cancel"},
		"a turn":                  {"", "Waiting for the agent in session 4215d7d1 to finish its current turn", ""},
	} {
		t.Run(name, func(t *testing.T) {
			out := make(signalled, 8)
			end := noticeWhile(out, "4215d7d1", func() string { return test.waiting })
			select {
			case text := <-out:
				end()
				if !strings.HasPrefix(text, test.want) || test.never != "" && strings.Contains(text, test.never) {
					t.Errorf("said %q", text)
				}
			case <-t.Context().Done():
				end()
				t.Fatal("said nothing")
			}
		})
	}
}
