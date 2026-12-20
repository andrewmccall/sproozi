package main

import (
	"cmp"
	"errors"
	"io/fs"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// Codex's supervisor adapter functions that read its native home. Its launch
// is prepareCodexLaunch (launch.go) and its journal reader is observer.go.

// errCodexUnsettled reports a journal that shows no running turn but may be
// about to: a turn ended, or input arrived, less than inputSettle ago.
var errCodexUnsettled = errors.New("codex journal has not settled after its final turn")

// observeCodexTurn reports the conversation's final turn once it ended. For
// a gated stop it must also have settled: Codex starts a prompt queued during
// a turn just after that turn ends, without recording the queue, and a prompt
// typed just before the stop may not have reached the journal. Quitting Codex
// then would interrupt that turn.
func (s *server) observeCodexTurn() (string, string, error) {
	s.mu.Lock()
	c := s.config
	id, since := s.threadID, s.launchedAt
	gated := s.life.phase == phaseGated
	typed := s.inputGeneration != 0 && !s.inputSettled()
	s.mu.Unlock()
	state, written, err := readCodexJournal(codexHome, id, c.RolloutMaxBytes, since)
	if err != nil {
		if state.ThreadID != "" && s.endsUnsaved(err, written) {
			return state.ThreadID, "", nil
		}
		return "", "", err
	}
	state.InterruptedTurn = s.interrupted
	thread, turn, err := endedCodexTurn(state, c.RolloutMaxBytes, c.Task)
	if err != nil && s.endsUnsaved(err, written) {
		if _, running, _, readErr := harness.CodexLastTurn(codexHome, harness.CodexRollout{Path: state.Path},
			c.RolloutMaxBytes); readErr == nil && !running {
			return state.ThreadID, "", nil
		}
	}
	if err == nil && gated && (typed || time.Since(written).Abs() < inputSettle) {
		return "", "", errCodexUnsettled
	}
	return thread, turn, err
}

// codexOpen is the conversation whose last turn began last, as a stop keeps
// (readCodexJournal), though that turn may have no end.
func (s *server) codexOpen() (thread string, known bool) {
	s.mu.Lock()
	id, maxBytes, since := s.threadID, s.config.RolloutMaxBytes, s.launchedAt
	s.mu.Unlock()
	rollouts, err := harness.CodexRollouts(codexHome)
	if err != nil {
		// Codex makes the directory with its first turn.
		return id, errors.Is(err, fs.ErrNotExist)
	}
	sortCodexRollouts(rollouts, id)
	var kept string
	unread := false
	var began time.Time
	longTurns := codexTurnReads * maxBytes
	for budget := codexMetaBudget; len(rollouts) != 0; rollouts = rollouts[1:] {
		if budget <= 0 || longTurns <= 0 {
			unread = true
			break
		}
		rollout := rollouts[0]
		if kept != "" && rollout.Written.Before(since) {
			break
		}
		kind, complete, read, err := harness.ReadCodexThreadKind(codexHome, rollout)
		budget -= read
		if err == nil && (kind != harness.CodexPerson || !complete) {
			unread = unread || !complete
			continue
		}
		turn, running, long, turnErr := harness.CodexLastTurn(codexHome, rollout, maxBytes)
		longTurns -= long
		if err = cmp.Or(err, turnErr); err == nil && turn.IsZero() && (!running || rollout.Superseded) {
			// It had no turn, unless it is damaged.
			if _, err = harness.ReadCodexState(codexHome, rollout.ThreadID, maxBytes); err == nil {
				continue
			}
		}
		switch {
		case err != nil && kept == "":
			// It may be the one in use, whose capture then says what is lost.
			return rollout.ThreadID, true
		case err == nil && (kept == "" || turn.After(began)):
			kept, began = rollout.ThreadID, turn
		}
	}
	return cmp.Or(kept, id), kept != "" || !unread
}

// codexTurnless reports a first visit with no Codex conversation to keep:
// Codex writes its journal only once a turn starts.
func (s *server) codexTurnless() bool { return !codexJournalExists(codexHome) }

// codexWaiting is what a graceful stop of Codex waits for: its first turn
// until its journal exists, then the current one. Once that turn ended, what
// is left is a journal that has not settled or that the stop does not accept.
// A task waits for its own turn to complete, so one that failed is still
// waited for.
func (s *server) codexWaiting() string {
	s.mu.Lock()
	c := s.config
	id, since := s.threadID, s.launchedAt
	s.mu.Unlock()
	if c.Task == "" {
		state, _, err := readCodexJournal(codexHome, id, c.RolloutMaxBytes, since)
		if errors.Is(err, errCodexSubagent) {
			return "a Codex subagent to finish its turn"
		}
		if errors.Is(err, errCodexElsewhere) {
			return "another Codex conversation to finish its turn"
		}
		if errors.Is(err, errCodexRunning) {
			return turnWaiting(harness.NativeCodex, true)
		}
		if errors.Is(err, harness.ErrCodexThreads) {
			return "Codex, whose home holds more threads than a stop can check"
		}
		if errors.Is(err, harness.ErrStateTooLarge) {
			return "Codex, whose conversation is larger than a stop can save"
		}
		if errors.Is(err, errJournalRowIncomplete) {
			return "Codex, whose conversation files have an incomplete line"
		}
		// Before the first turn there are no files.
		if errors.Is(err, harness.ErrStateRefused) && !errors.Is(err, fs.ErrNotExist) {
			return "Codex, whose conversation files are damaged"
		}
		if err == nil {
			state.InterruptedTurn = s.interrupted
			// The same check as the stop's, so that the reason is the stop's.
			if _, _, err = endedCodexTurn(state, c.RolloutMaxBytes, ""); err == nil {
				return "Codex's session journal to settle"
			}
			if errors.Is(err, harness.ErrCodexToolsPending) {
				return "a Codex tool call to record its result"
			}
		}
	}
	return turnWaiting(harness.NativeCodex, codexJournalExists(codexHome))
}
