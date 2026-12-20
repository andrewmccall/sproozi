package interrupted

import (
	"bytes"
	"cmp"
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
	// gone: the agent deleted it.
	gone State = "gone"
	// olderHelper is cutTurn with an earlier release's helper, which can't save one.
	olderHelper State = "older helper"
)

// States are those a current helper meets.
var States = []State{endedTurn, cutTurn, damaged, gone}

// Leave leaves the conversation the visit started from in that state.
func (s *Sandbox) Leave(t *testing.T, state State) {
	t.Helper()
	s.end(t, Ending{Open: openSame, State: state})
}

// CheckGraceful checks what a graceful stop of the conversation the visit
// started from kept, whose agent ended as it was asked to.
func (s *Sandbox) CheckGraceful(t *testing.T, state State, stopped session.Stopped) {
	t.Helper()
	opens := state == endedTurn || state == cutTurn
	if opens == (stopped.Exit != nil) || !opens && (!stopped.Exit.Stopped() || stopped.Exit.Lost != session.LostConversation) {
		t.Fatalf("exit %+v", stopped.Exit)
	}
	thread := Thread
	if !opens {
		thread = ""
	}
	meta, err := checkpoint.Inspect(stopped.Checkpoint, maxBytes)
	if err != nil || meta.SHA256 != stopped.CheckpointDigest || meta.ThreadID != thread || stopped.ThreadID != thread ||
		meta.Interrupted != (state == cutTurn) {
		t.Fatalf("checkpoint %+v of %q: %v", meta, stopped.ThreadID, err)
	}
	s.checkUnopened(t, state, stopped.Checkpoint)
	CheckFile(t, stopped.Checkpoint, "after")
}

// checkUnopened checks that a saved session names a conversation that was open and
// can't be opened again, with its file, which it keeps as it is.
func (s *Sandbox) checkUnopened(t *testing.T, state State, data []byte) {
	t.Helper()
	summary, err := checkpoint.Describe(data, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	switch u := summary.Unopened; {
	case state != damaged && state != gone:
		if u != nil {
			t.Errorf("couldn't open %+v", u)
		}
	case u == nil || (u.Path == "") != (state == gone):
		t.Errorf("says of the conversation that was open: %+v", u)
	case state == damaged && !strings.HasSuffix(s.Journal, filepath.FromSlash(u.Path)):
		t.Errorf("names the file %s, not %s", u.Path, s.Journal)
	}
}

// LeaveUnprompted leaves the sandbox of a first visit that nobody prompted.
func (s *Sandbox) LeaveUnprompted(t *testing.T) {
	t.Helper()
	s.end(t, Ending{First: true, Open: openNone, State: endedTurn})
}

// CheckUnprompted checks that a graceful stop of such a visit kept the files it
// changed and claims no loss.
func (s *Sandbox) CheckUnprompted(t *testing.T, stopped session.Stopped) {
	t.Helper()
	if stopped.ThreadID != "" || stopped.Exit != nil {
		t.Fatalf("kept the conversation %q, exit %+v", stopped.ThreadID, stopped.Exit)
	}
	CheckFile(t, stopped.Checkpoint, "after")
}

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
func CheckEndings(t *testing.T, pasts []time.Duration,
	stop func(*testing.T, *Sandbox, Ending) session.Stopped) {
	t.Helper()
	for _, kind := range harness.ManagedKinds() {
		for _, e := range []Ending{{Open: openSame}, {Open: openNew}, {Open: openUnknown}, {First: true, Open: openNew},
			{First: true, Open: openNone}, {First: true, Open: openUnknown}} {
			for _, state := range append(States, olderHelper) {
				e.State = state
				e := e
				if e.Open == openNone && e.State != endedTurn {
					continue
				}
				t.Run(fmt.Sprintf("%s/first=%v/%s/%s", kind, e.First, e.Open, e.State), func(t *testing.T) {
					t.Parallel()
					s := New(t, kind)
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
// conversation that a resume opens, if it was named and can be read. Then lost is
// what the session must be told. Only an earlier release's helper loses the files.
func (e Ending) keeps() (opens string, files bool, lost session.Lost) {
	// Without a word of the supervisor, it is the one that was written last.
	unknown := e.Open == openUnknown || e.Cause == ""
	switch {
	case e.State == olderHelper && e.Open == openUnknown && !e.First:
		// Only the one that the visit started from is known, and its turn ended.
		return Thread, true, session.LostConversation
	case e.State == olderHelper:
		return "", false, session.LostAll
	case e.Open == openNone, e.State == gone && unknown && e.First:
		// There is none to open, and nothing says that there was one.
		return "", true, ""
	case e.State == gone && unknown && e.moved():
		return Thread, true, ""
	case e.State == damaged, e.State == gone:
		return "", true, session.LostConversation
	}
	return e.thread(), true, ""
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
	if e.State == gone {
		if err := os.Remove(s.Journal); err != nil {
			t.Fatal(err)
		}
	}
}

// check checks that a stop of a visit that ended so kept what it must, that the
// checkpoint is of the conversation the stop names, and what the session is told:
// what was lost, whether the last turn was cut, and whether the agent crashed.
func (s *Sandbox) check(t *testing.T, e Ending, stopped session.Stopped) {
	t.Helper()
	if stopped.Exit == nil {
		t.Fatal("the stop has no exit")
	}
	var opens, file string
	var cut bool
	if len(stopped.Checkpoint) != 0 {
		meta, err := checkpoint.Inspect(stopped.Checkpoint, maxBytes)
		if err != nil || meta.ThreadID != stopped.ThreadID || meta.SHA256 != stopped.CheckpointDigest {
			t.Fatalf("names %q but kept a checkpoint of %q: %v", stopped.ThreadID, meta.ThreadID, err)
		}
		opens, file, cut = meta.ThreadID, text(t, stopped.Checkpoint), meta.Interrupted
	} else if stopped.ThreadID != stopped.Launch.ThreadID && !e.First {
		t.Errorf("names %q without a checkpoint of it", stopped.ThreadID)
	}
	want, files, lost := e.keeps()
	if files && opens != want {
		t.Errorf("a resume opens the conversation %q, not %q", opens, want)
	}
	if files && lost == session.LostConversation && e.State != olderHelper {
		s.checkUnopened(t, e.State, stopped.Checkpoint)
	}
	if want := opens == e.thread() && opens != "" && e.State == cutTurn; cut != want {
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

// texts is what File holds in each saved session, by its digest. Many stops keep the
// same one, so each is restored once.
var texts sync.Map

// text is what File holds in a saved session.
func text(t *testing.T, saved []byte) string {
	t.Helper()
	restore := sync.OnceValues(func() (string, error) {
		from, err := checkpoint.NewReader(bytes.NewReader(saved), maxBytes)
		if err != nil {
			return "", err
		}
		defer from.Close()
		target := filepath.Join(testutil.PrivateDir(t), "session")
		if err = from.Restore(t.Context(), cmp.Or(from.Summary.Harness, harness.NativeCodex), target, ""); err != nil {
			return "", err
		}
		data, err := os.ReadFile(filepath.Join(target, "workspace", File))
		return string(data), err
	})
	found, _ := texts.LoadOrStore(sha256.Sum256(saved), restore)
	held, err := found.(func() (string, error))()
	if err != nil {
		t.Fatal(err)
	}
	return held
}
