package interrupted

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// openUnknown is openNew, but the supervisor could not find it. Of a resumed
	// visit, it reports the conversation the person left.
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
	// noSpace is endedTurn with no room left for the copy of Git's objects that
	// every capture makes, so the files can't be saved either.
	noSpace State = "no space"
	// olderHelper is cutTurn with a helper that can't save one, nor files alone.
	olderHelper State = "older helper"
)

// States are those a current helper meets.
var States = []State{endedTurn, cutTurn, damaged, tooLarge, noSpace}

// Leave leaves the conversation the visit started from in that state.
func (s *Sandbox) Leave(t *testing.T, state State) {
	t.Helper()
	s.end(t, Ending{Open: openSame, State: state})
}

// CheckGraceful checks what a graceful stop of the conversation the visit
// started from kept, whose agent ended as it was asked to.
func (s *Sandbox) CheckGraceful(t *testing.T, state State, stopped session.Stopped) {
	t.Helper()
	saved, lost, file := state == endedTurn || state == cutTurn, session.LostConversation, "after"
	if state == noSpace {
		lost, file = session.LostAll, "before"
	}
	if saved == (stopped.Exit != nil) || !saved && (!stopped.Exit.Stopped() || stopped.Exit.Lost != lost) {
		t.Fatalf("exit %+v", stopped.Exit)
	}
	if state == noSpace && len(stopped.Checkpoint) == 0 && stopped.ThreadID == stopped.Launch.ThreadID {
		// The session still has the checkpoint that the visit started from.
		return
	}
	meta, err := checkpoint.Inspect(stopped.Checkpoint, maxBytes)
	if err != nil || meta.SHA256 != stopped.CheckpointDigest || meta.ThreadID != Thread || stopped.ThreadID != Thread ||
		meta.Interrupted != (state == cutTurn) {
		t.Fatalf("checkpoint %+v of %q: %v", meta, stopped.ThreadID, err)
	}
	files, _, err := checkpoint.Workspace(stopped.Checkpoint, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	CheckFile(t, files, file)
}

// LeaveUnprompted leaves the sandbox of a first visit that nobody prompted.
func (s *Sandbox) LeaveUnprompted(t *testing.T, state State) {
	t.Helper()
	s.end(t, Ending{First: true, Open: openNone, State: state})
}

// CheckUnprompted checks that a graceful stop of such a visit kept the files it
// changed and claims no loss, or says so when there was no room to save them.
func (s *Sandbox) CheckUnprompted(t *testing.T, state State, stopped session.Stopped) {
	t.Helper()
	if stopped.ThreadID != "" || len(stopped.Checkpoint) != 0 {
		t.Fatalf("kept a conversation: %+v", stopped)
	}
	if state == noSpace {
		if len(stopped.Workspace) != 0 || !stopped.Exit.Stopped() || stopped.Exit.Lost != session.LostAll {
			t.Fatalf("%d bytes of files, exit %+v", len(stopped.Workspace), stopped.Exit)
		}
		return
	}
	if stopped.Exit != nil {
		t.Fatalf("exit %+v", stopped.Exit)
	}
	CheckFile(t, stopped.Workspace, "after")
}

// UnpromptedStates are those that a visit nobody prompted can be left in.
var UnpromptedStates = []State{endedTurn, noSpace}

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
	// Crash: the placement's process dies once it has decided what the visit
	// keeps, before the stop is recorded, and the stop is repeated.
	Crash bool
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
		for _, e := range []Ending{{Open: openSame}, {Open: openNew}, {Open: openUnknown}, {First: true, Open: openNew},
			{First: true, Open: openNone}, {First: true, Open: openUnknown}} {
			for _, state := range append(States, olderHelper) {
				e.State = state
				e := e
				if e.Open == openNone && e.State != endedTurn && e.State != noSpace {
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
							if e.Cause == "" && !e.First && e.Open != openSame {
								continue
							}
							byItself := cause == harness.NativeExitSelf || cause == harness.NativeExitFailed
							if past != pasts[0] && (byItself || state != cutTurn && e.Open != openNone) ||
								cause == harness.NativeExitDeadline && past > 0 {
								// The clock decides only whose a signal was, or an end without
								// a report, so one state covers it.
								continue
							}
							for _, e.Crash = range []bool{false, true} {
								if e.Crash && (past != pasts[0] || cause != harness.NativeExitDeadline) {
									// A repeated stop reads what was decided, whatever the cause.
									continue
								}
								t.Run(fmt.Sprintf("%s/%s/crash=%v", e.Past, end.name, e.Crash), func(t *testing.T) {
									t.Parallel()
									s.check(t, e, stop(t, s, e))
								})
							}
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
	case e.moved():
		return moved
	}
	return Thread
}

// moved: the person left the conversation a resumed visit started from.
func (e Ending) moved() bool { return !e.First && e.Open != openSame }

// keeps is what the stop must keep, whatever ended the visit: the files, and the
// conversation if it was named, can be read and fits. Without room to copy Git's
// objects nothing can be saved. Then lost is what the
// session must be told.
func (e Ending) keeps() (conversation, files bool, lost session.Lost) {
	switch {
	case e.State == noSpace:
		return false, false, session.LostAll
	case e.Open == openNone && e.Cause != "":
		return false, true, ""
	case e.State == olderHelper && e.Open == openUnknown && !e.First:
		// It can save the conversation the person left, whose turn ended.
		return false, true, session.LostConversation
	case e.State == olderHelper && e.Open != openNone:
		return false, false, session.LostAll
	case e.Open == openNone, e.Open == openUnknown, e.Cause == "" && e.First, e.State == damaged, e.State == tooLarge:
		return false, true, session.LostConversation
	}
	return true, true, ""
}

// Report is the supervisor's exit report, empty when there was none.
func (e Ending) Report() string {
	if e.Cause == "" {
		return ""
	}
	thread, open := e.thread(), harness.NativeOpen("")
	switch e.Open {
	case openNone:
		open = harness.NativeOpenNone
	case openUnknown:
		thread, open = Thread, harness.NativeOpenUnknown
		if e.First {
			thread = ""
		}
	}
	return fmt.Sprintf(`{"code":%d,"cause":%q,"thread":%q,"open":%q}`, e.Code, e.Cause, thread, open)
}

// end leaves the sandbox as the visit did.
func (s *Sandbox) end(t *testing.T, e Ending) {
	t.Helper()
	s.NoSpace = e.State == noSpace
	if e.Open == openNone {
		if err := os.Remove(s.Journal); err != nil {
			t.Fatal(err)
		}
		return
	}
	rows := s.completed
	switch e.State {
	case cutTurn, olderHelper:
		rows += s.cut
		s.Older = e.State == olderHelper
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

// check checks that a stop of a visit that ended so kept what it must, that the
// checkpoint is of the conversation the stop names, and what the session is told:
// what was lost, whether the last turn was cut, and whether the agent crashed.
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
		conversation, file, cut = meta.ThreadID, text(t, files), meta.Interrupted
	} else if stopped.ThreadID != stopped.Launch.ThreadID && !e.First {
		t.Errorf("names %q without a checkpoint of it", stopped.ThreadID)
	}
	if len(stopped.Workspace) != 0 {
		file = text(t, stopped.Workspace)
	}
	kept, files, lost := e.keeps()
	if kept && conversation != e.thread() {
		t.Errorf("kept the conversation %q, not %q", conversation, e.thread())
	}
	if want := kept && e.State == cutTurn; cut != want {
		t.Errorf("its last turn is interrupted: %v", cut)
	}
	if (file == "after") != files {
		t.Errorf("kept the file %q", file)
	}
	if stopped.Exit.Lost != lost {
		t.Errorf("says it lost %q, not %q: exit %+v", stopped.Exit.Lost, lost, stopped.Exit)
	}
	signalled := e.Cause == harness.NativeExitTerminated || e.Cause == ""
	if want := e.Cause == harness.NativeExitDeadline || signalled && e.Past >= 0; stopped.Exit.Deadline != want {
		t.Errorf("its deadline stopped it: %v", stopped.Exit.Deadline)
	}
	if want := e.Cause == harness.NativeExitSelf && e.Code != 0 || e.Cause == "" && e.Past < 0; stopped.Exit.Failed() != want {
		t.Errorf("is a failure: %v, exit %+v", !want, stopped.Exit)
	}
}

// texts is what File holds in each captured workspace, by its digest. Many
// stops keep the same one, so each is restored once.
var texts sync.Map

// text is what File holds in a captured workspace.
func text(t *testing.T, files []byte) string {
	t.Helper()
	restore := sync.OnceValues(func() (string, error) {
		target := filepath.Join(testutil.PrivateDir(t), "workspace")
		if err := workspace.Restore(t.Context(), files, target, maxBytes); err != nil {
			return "", err
		}
		data, err := os.ReadFile(filepath.Join(target, File))
		return string(data), err
	})
	found, _ := texts.LoadOrStore(sha256.Sum256(files), restore)
	held, err := found.(func() (string, error))()
	if err != nil {
		t.Fatal(err)
	}
	return held
}
