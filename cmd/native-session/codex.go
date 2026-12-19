package main

import (
	"bytes"
	"errors"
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
		return "", "", err
	}
	state.InterruptedTurn = s.interrupted
	thread, turn, err := endedCodexTurn(state, c.InstructionDigest, c.RolloutMaxBytes, c.Task)
	if err == nil && gated && (typed || time.Since(written).Abs() < inputSettle) {
		return "", "", errCodexUnsettled
	}
	return thread, turn, err
}

// codexOpen is the conversation a person used last, past any fork that has no
// turn of its own.
func (s *server) codexOpen() string {
	s.mu.Lock()
	id, maxBytes := s.threadID, s.config.RolloutMaxBytes
	s.mu.Unlock()
	rollouts, err := harness.CodexRollouts(codexHome)
	if err != nil {
		return id
	}
	sortCodexRollouts(rollouts, id)
	for budget := codexMetaBudget; len(rollouts) != 0 && budget > 0; rollouts = rollouts[1:] {
		rollout := rollouts[0]
		kind, known, read, err := harness.ReadCodexThreadKind(codexHome, rollout)
		if budget -= read; err != nil {
			// It may be the one in use, whose capture then says what is lost.
			return rollout.ThreadID
		}
		if kind != harness.CodexPerson || !known {
			continue
		}
		state, err := harness.ReadCodexState(codexHome, rollout.ThreadID, maxBytes)
		if err != nil || bytes.Contains(state.Rollout, []byte(`"task_started"`)) {
			return rollout.ThreadID
		}
	}
	return id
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
		if errors.Is(err, harness.ErrCodexThreads) {
			return "Codex, whose home holds more threads than a stop can check"
		}
		if err == nil {
			state.InterruptedTurn = s.interrupted
			if _, _, err = harness.EndedCodexTurn(state, c.RolloutMaxBytes); err == nil {
				return "Codex's session journal to settle"
			}
		}
	}
	return turnWaiting(harness.NativeCodex, codexJournalExists(codexHome))
}
