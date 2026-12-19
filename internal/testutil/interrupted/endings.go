package interrupted

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// moved is the conversation a person moved to during the visit.
const moved = "01a126e8-288d-7350-9b52-000000000001"

// Open is the conversation open when a visit ended, and what its supervisor
// reported of it.
type Open string

const (
	// openSame is the one a resumed visit started from.
	openSame Open = "same"
	// openNew is a first visit's, or the one the person moved to.
	openNew Open = "new"
	// openNone: a first visit had none, as reported.
	openNone Open = "none"
	// openUnknown: a first visit had one that the report does not name.
	openUnknown Open = "unknown"
)

// State is how that conversation's journal ends.
type State string

const (
	endedTurn State = "ended turn"
	cutTurn   State = "cut turn"
	damaged   State = "damaged"
	// tooLarge fits the limit as it is, but not in a checkpoint.
	tooLarge State = "too large"
)

// Ending is one way for a visit to end without a graceful stop.
type Ending struct {
	First bool
	// Cause is what the supervisor reported, empty when there was no report.
	Cause harness.NativeExitCause
	// Code is the agent's exit code: 0 when the person quit it.
	Code  int
	Open  Open
	State State
	// Past is how far the placement's clock is past the deadline.
	Past time.Duration
}

// CheckEndings runs stop for each managed harness over every ending that can
// arise at each of those clocks (Ending.Past), in the sandbox as that visit left it, and
// checks what it kept. It leaves out what nothing can tell apart: that the
// person moved to another conversation, when the supervisor ended without a
// report.
func CheckEndings(t *testing.T, instructions string, pasts []time.Duration,
	stop func(*testing.T, *Sandbox, Ending) session.Stopped) {
	t.Helper()
	for _, kind := range harness.ManagedKinds() {
		for _, e := range []Ending{{Open: openSame}, {Open: openNew}, {First: true, Open: openNew},
			{First: true, Open: openNone}, {First: true, Open: openUnknown}} {
			for _, state := range []State{endedTurn, cutTurn, damaged, tooLarge} {
				e.State = state
				e := e
				if e.Open == openNone && e.State != endedTurn {
					continue
				}
				t.Run(fmt.Sprintf("%s/first=%v/%s/%s", kind, e.First, e.Open, e.State), func(t *testing.T) {
					t.Parallel()
					s := New(t, kind, instructions)
					s.end(t, e)
					for _, past := range pasts {
						for _, end := range []struct {
							name  string
							cause harness.NativeExitCause
							code  int
						}{{"deadline", harness.NativeExitDeadline, -1}, {"terminated", harness.NativeExitTerminated, -1},
							{"exit by the person", harness.NativeExitSelf, 0}, {"crash", harness.NativeExitSelf, 1},
							{"failed stop", harness.NativeExitFailed, -1}, {"no report", "", 137}} {
							e, cause := e, end.cause
							e.Past, e.Cause, e.Code = past, cause, end.code
							if e.Cause == "" && (e.Open == openNew || e.Open == openNone) {
								continue
							}
							byItself := cause == harness.NativeExitSelf || cause == harness.NativeExitFailed
							if byItself && past != pasts[0] || cause == harness.NativeExitDeadline && past > 0 {
								// The clock decides nothing of the first two, and the
								// same of a reported deadline from the skew on.
								continue
							}
							t.Run(fmt.Sprintf("%s/%s", e.Past, end.name), func(t *testing.T) {
								t.Parallel()
								s.check(t, e, stop(t, s, e))
							})
						}
					}
				})
			}
		}
	}
}

// thread is the conversation open when the visit ended.
func (e Ending) thread() string {
	switch {
	case e.Open == openNone:
		return ""
	case e.Open == openNew && !e.First:
		return moved
	}
	return Thread
}

// Report is the supervisor's exit report, empty when there was none.
func (e Ending) Report() string {
	if e.Cause == "" {
		return ""
	}
	thread, none := e.thread(), e.Open == openNone
	if e.Open == openUnknown {
		thread = ""
	}
	return fmt.Sprintf(`{"code":%d,"cause":%q,"thread":%q,"none":%v}`, e.Code, e.Cause, thread, none)
}

// end leaves the sandbox as the visit did.
func (s *Sandbox) end(t *testing.T, e Ending) {
	t.Helper()
	if e.Open == openNone {
		if err := os.Remove(s.Journal); err != nil {
			t.Fatal(err)
		}
		return
	}
	rows := s.completed
	switch e.State {
	case cutTurn:
		rows += s.cut
	case damaged:
		rows = "{damaged}\n{}\n"
	case tooLarge:
		last := strings.LastIndex(strings.TrimSuffix(rows, "\n"), "\n") + 1
		rows = rows[:last] + "{" + strings.Repeat(" ", maxBytes*13/16) + rows[last+1:]
	}
	if e.thread() == moved {
		s.Rewrite(t, s.completed)
		s.Journal = filepath.Join(s.Home, filepath.FromSlash(strings.ReplaceAll(s.path, Thread, moved)))
		if err := os.MkdirAll(filepath.Dir(s.Journal), 0o700); err != nil {
			t.Fatal(err)
		}
		rows = strings.ReplaceAll(rows, Thread, moved)
	}
	s.Rewrite(t, rows)
}

// check checks what a stop kept of a visit that ended so. The files always, and
// the conversation unless it can't be read or found. The checkpoint is of the
// conversation the stop names and says whether its last turn was cut, and the
// exit says that work was lost exactly when some was. Only a crash is a failure.
func (s *Sandbox) check(t *testing.T, e Ending, stopped session.Stopped) {
	t.Helper()
	if stopped.Exit == nil {
		t.Fatal("the stop has no exit")
	}
	var conversation, file string
	var cut bool
	if len(stopped.Checkpoint) != 0 {
		meta, err := checkpoint.Inspect(stopped.Checkpoint, maxBytes)
		if err != nil || meta.ThreadID != stopped.ThreadID || meta.SHA256 != stopped.CheckpointDigest {
			t.Fatalf("names %q but kept a checkpoint of %q: %v", stopped.ThreadID, meta.ThreadID, err)
		}
		files, _, err := checkpoint.Workspace(stopped.Checkpoint, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		conversation, file, cut = meta.ThreadID, s.text(t, files), meta.Interrupted
	} else if stopped.ThreadID != stopped.Launch.ThreadID && !e.First {
		t.Errorf("names %q without a checkpoint of it", stopped.ThreadID)
	}
	if len(stopped.Workspace) != 0 {
		file = s.text(t, stopped.Workspace)
	}
	if file != "after" {
		t.Errorf("kept the file %q", file)
	}
	var lost session.Lost
	switch {
	case e.Open == openUnknown || e.State == damaged || e.State == tooLarge:
		// What was kept under the same ID is the conversation as last saved.
		lost = session.LostConversation
	case conversation != e.thread():
		t.Errorf("kept the conversation %q", conversation)
	}
	if stopped.Exit.Lost != lost {
		t.Errorf("says it lost %q, but lost %q: exit %+v", stopped.Exit.Lost, lost, stopped.Exit)
	}
	if want := lost == "" && e.State == cutTurn; cut != want {
		t.Errorf("its last turn is interrupted: %v", cut)
	}
	if want := e.Cause == harness.NativeExitSelf && e.Code != 0 || e.Cause == "" && e.Past < 0; stopped.Exit.Failed() != want {
		t.Errorf("is a failure: %v, exit %+v", !want, stopped.Exit)
	}
}

// text is text over captures of s, which all the stops of one ending share.
func (s *Sandbox) text(t *testing.T, files []byte) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sha256.Sum256(files)
	if _, ok := s.texts[key]; !ok {
		s.texts[key] = text(t, files)
	}
	return s.texts[key]
}

// text is what File holds in a captured workspace.
func text(t *testing.T, files []byte) string {
	t.Helper()
	target := filepath.Join(testutil.PrivateDir(t), "workspace")
	if err := workspace.Restore(t.Context(), files, target, maxBytes); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(target, File))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
