package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// observeTaskTurn returns the thread and final turn of a Codex journal whose
// final turn ended, completed or not. It is neither capture nor a writer
// fence. The workload can modify this journal; a successful observation only
// permits graceful quit before the runtime independently stops and observes
// the entire container. A task's stop is its completion, so for a launch with
// a task the turn must have completed and must carry the task's prompt. A
// task launch never resumes a conversation (NativeLaunch.Validate), so the
// turn is the task's own.
func observeTaskTurn(home, selected string, maxBytes int64, task string) (string, string, error) {
	state, _, err := readCodexJournal(home, selected, maxBytes, launch{})
	if err != nil {
		return "", "", err
	}
	return endedCodexTurn(state, maxBytes, task)
}

// errCodexSubagent reports a thread Codex started itself that still runs a
// turn, after the conversation's own turn ended.
var errCodexSubagent = errors.New("codex subagent has not ended its turn")

// codexMetaBudget bounds the first rows one look at a Codex home reads, about
// 22 KiB a thread; tests replace it.
var codexMetaBudget = 64 << 20

// codexTurnReads bounds how often one look reads back as far as a rollout may
// be large, to find the start of a turn longer than a rollout's end shows.
const codexTurnReads = 8

// errCodexRunning reports a turn of the conversation itself that has not ended,
// when its rollouts can't be read; errCodexSubagent and errCodexElsewhere
// report others'.
var errCodexRunning = errors.New("codex conversation has not ended its turn")

// cannotBeSaved reports a conversation that no wait lets a stop save whole: it is
// damaged, its last row was cut short, or it is larger than any checkpoint, or
// Codex's home holds more threads than a stop can check.
func cannotBeSaved(err error) bool {
	return (errors.Is(err, harness.ErrStateRefused) || errors.Is(err, harness.ErrCodexThreads) ||
		errors.Is(err, harness.ErrRowCut)) &&
		!errors.Is(err, errCodexRunning) && !errors.Is(err, errCodexSubagent) && !errors.Is(err, errCodexElsewhere)
}

// endsUnsaved reports that a stop goes on although the conversation can't be
// saved whole: its turn ended, and its files were last written long enough ago for
// no write to be under way. The stop names the conversation, its capture saves what
// there is, and the placement says what is lost. Waiting would leave a person only
// a cancel, which discards everything.
func (s *server) endsUnsaved(err error, written time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cannotBeSaved(err) && (s.life.phase.over() || s.life.phase.stopping() && still(written))
}

// still reports a file last written so long ago that no write to it is under way.
func still(written time.Time) bool {
	return time.Since(written).Abs() >= max(turnlessSettle, inputSettle)
}

// errCodexElsewhere reports another conversation of the person's that still
// runs a turn. The app server runs those of several clients at once.
var errCodexElsewhere = errors.New("another codex conversation has not ended its turn")

// readCodexJournal reads the bounded rollout of the conversation a stop keeps,
// and when it was last written. That is the one a person used last: a command
// such as /new or /clear starts another thread, whose rollout appears with its
// first turn. Its last turn began last; an older conversation can be written to
// after that, as when its own turn ends later. A thread of Codex's own, such as
// a subagent or a review, or of a codex exec the agent ran, is never it.
// selected is the conversation the visit resumed, if any: it decides between
// two written at the same time, as a restored fork and its base are.
//
// It reads the rollouts written after Codex was launched, any of which may have a
// turn running, and of the older ones only as far as the conversation, the last one
// written first. However many there are, older ones don't hold a stop. Nor does a
// turn that began before the launch, or a last row that was cut short: the client
// may stay open after a write that failed.
func readCodexJournal(home, selected string, maxBytes int64, launched launch) (harness.CodexState, time.Time, error) {
	none := harness.CodexState{}
	rollouts, err := harness.CodexRollouts(home)
	if err != nil {
		return none, time.Time{}, err
	}
	sortCodexRollouts(rollouts, selected)
	// kept is the conversation, and unused a fork with no turn of its own,
	// which adds nothing to the one before it.
	// unknown is a rollout written after it whose first row is being written, and
	// damaged one that has none.
	var kept, unused, unknown string
	var damaged harness.CodexRollout
	var began, keptAt time.Time
	longTurns := codexTurnReads * maxBytes
	budget, running := codexMetaBudget, map[string]error{}
	for _, rollout := range rollouts {
		old := rollout.Written.Before(launched.at)
		if old && kept != "" {
			break
		}
		if budget <= 0 || longTurns <= 0 {
			return harness.CodexState{ThreadID: kept}, keptAt, withRunning(harness.ErrCodexThreads, kept, running)
		}
		kind, known, read, err := harness.ReadCodexThreadKind(home, rollout)
		if err != nil {
			return unreadable(rollout, kept, err)
		}
		budget -= read
		if kind == harness.CodexOther || kind == harness.CodexSubagent && old {
			continue
		}
		if !known {
			switch {
			case still(rollout.Written):
				damaged = cmp.Or(damaged, rollout)
			case kept == "":
				unknown = cmp.Or(unknown, rollout.ID)
			}
			continue
		}
		turn, err := harness.CodexLastTurn(home, rollout, maxBytes)
		if err != nil {
			return unreadable(rollout, kept, err)
		}
		longTurns -= turn.Read
		// The person went back in this thread, which goes on in another rollout.
		// What they prompted here still says when they last used it.
		inTurn := !rollout.Superseded && launched.runs(rollout, turn)
		switch {
		case kind == harness.CodexSubagent:
			if inTurn {
				running[rollout.ThreadID] = errCodexSubagent
			}
			continue
		case inTurn && !old:
			running[rollout.ThreadID] = elsewhere{errCodexElsewhere, rollout.Path}
		}
		if turn.Began.IsZero() {
			unused = cmp.Or(unused, rollout.ThreadID)
		} else if kept == "" || turn.Began.After(began) {
			kept, began, keptAt = rollout.ThreadID, turn.Began, rollout.Written
		}
	}
	if kept = cmp.Or(kept, unused); kept == "" {
		return noCodexThread(unknown, damaged, running)
	}
	state, err := harness.ReadCodexState(home, kept, maxBytes)
	if err != nil {
		return harness.CodexState{ThreadID: kept}, keptAt, withRunning(err, kept, running)
	}
	if unknown != "" && !continues(state, unknown) {
		// The last used one has no first row yet. One that the conversation
		// continues had its first row, and lost it.
		return none, time.Time{}, harness.ErrRowCut
	}
	// Listed before the rows were read, so check that none came since.
	info, err := os.Stat(filepath.Join(home, filepath.FromSlash(state.Path)))
	if err != nil {
		return none, time.Time{}, err
	}
	// Its own turn is judged by its rows.
	delete(running, kept)
	if !bytes.HasSuffix(state.Rollout, []byte{'\n'}) {
		return harness.CodexState{ThreadID: kept}, info.ModTime(), withRunning(harness.ErrRowCut, kept, running)
	}
	state.InterruptedTurn = launched.interrupted(state.Path, state.Rollout, func(rows []byte) string {
		before := state
		before.Rollout = rows
		return before.Unended(maxBytes)
	})
	return state, info.ModTime(), withRunning(nil, kept, running)
}

// runs reports a turn that began since the launch and goes on: after a last row that
// was cut short it does only while the file still changes.
func (l launch) runs(rollout harness.CodexRollout, turn harness.CodexTurn) bool {
	return turn.Running && turn.Start >= l.lengths[rollout.Path] && (!turn.Cut || !still(rollout.Written))
}

// unreadable is the answer when a rollout can't be read even by its owner. When it
// is the one used last, it is the conversation, which a stop can't save whole: the
// stop goes on once it is still, names it, and a resume opens a new chat. The
// helper's capture reads it the same way, so it is never taken for another.
func unreadable(rollout harness.CodexRollout, kept string, err error) (harness.CodexState, time.Time, error) {
	if kept != "" || !errors.Is(err, harness.ErrStateRefused) || errors.Is(err, fs.ErrNotExist) {
		return harness.CodexState{}, time.Time{}, err
	}
	return harness.CodexState{ThreadID: rollout.ThreadID}, rollout.Written, err
}

// noCodexThread is the answer when no rollout has a first row that can be read.
func noCodexThread(unknown string, damaged harness.CodexRollout,
	running map[string]error) (harness.CodexState, time.Time, error) {
	switch {
	case unknown != "":
		return harness.CodexState{}, time.Time{}, harness.ErrRowCut
	case damaged.ThreadID != "":
		return harness.CodexState{ThreadID: damaged.ThreadID}, damaged.Written, withRunning(harness.ErrRowCut, "", running)
	}
	return harness.CodexState{}, time.Time{}, fs.ErrNotExist
}

// sortCodexRollouts puts the conversation used last first.
func sortCodexRollouts(rollouts []harness.CodexRollout, selected string) {
	slices.SortStableFunc(rollouts, func(a, b harness.CodexRollout) int {
		if order := b.Written.Compare(a.Written); order != 0 || a.ThreadID == b.ThreadID {
			return order
		}
		if a.ThreadID == selected {
			return -1
		}
		return 1
	})
}

// continues reports a conversation that continues rollout.
func continues(state harness.CodexState, rollout string) bool {
	return slices.ContainsFunc(state.Bases, func(b harness.CodexBase) bool { return b.ThreadID == rollout })
}

// withRunning adds what still runs to the error of a conversation that can't be
// read, whose own rows can't show that its turn ended.
func withRunning(err error, kept string, running map[string]error) error {
	if running[kept] != nil {
		return errors.Join(err, errCodexRunning)
	}
	for _, other := range running {
		if err == nil {
			return other
		}
		return errors.Join(err, other)
	}
	return err
}

func endedCodexTurn(state harness.CodexState, maxBytes int64, task string) (string, string, error) {
	turn, completed, err := harness.EndedCodexTurn(state, maxBytes)
	if err != nil {
		return "", "", err
	}
	if err = harness.ValidateCodexContinuity(state, maxBytes); err != nil {
		return "", "", err
	}
	if task != "" && (!completed || !taskInTurn(state.Rollout, turn, task)) {
		return "", "", errors.New("submitted native task has no new completed turn")
	}
	return state.ThreadID, turn, nil
}

// taskInTurn binds completion to the actual submitted user text in the new
// native turn. A restored completed leaf cannot satisfy an initial task request.
func taskInTurn(rollout []byte, turn, task string) bool {
	var active string
	var matched bool
	for line := range bytes.SplitSeq(rollout, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string `json:"type"`
				TurnID  string `json:"turn_id"`
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if row.Type == codexEventRow && row.Payload.Type == "task_started" {
			active, matched = row.Payload.TurnID, false
		}
		if active == turn && row.Type == "response_item" && row.Payload.Type == "message" && row.Payload.Role == "user" {
			var text strings.Builder
			for _, c := range row.Payload.Content {
				if c.Type == "input_text" {
					text.WriteString(c.Text)
				}
			}
			if text.String() == task {
				matched = true
			}
		}
	}
	return active == turn && matched
}

// codexJournalExists reports whether Codex has started any native journal.
// Codex writes its rollout only once a turn starts, so a home without one
// has no conversation. Anything it cannot read counts as a journal, so an
// unreadable home never makes a visit turnless.
func codexJournalExists(home string) bool {
	found := false
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found || err != nil && !errors.Is(err, fs.ErrNotExist)
}
