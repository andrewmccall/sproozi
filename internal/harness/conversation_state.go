package harness

// ConversationState is one managed harness's conversation as a checkpoint
// carries it: the selected native files, never configuration or authority.
// Each managed kind's state type implements it, and the kind's registry entry
// captures it (Harness.CaptureState). internal/checkpoint reaches every
// format through these methods; docs/contributing/add-a-harness.md is the
// checklist for a new one. (NativeState is the supervisor's lifecycle state.)
type ConversationState interface {
	// Kind is the managed kind whose state this is.
	Kind() NativeKind
	// Thread is the harness conversation ID (`threadId`).
	Thread() string
	// FinalTurn validates the state and returns the turn a stop may end at:
	// its last one, which completed or ended on an error or an interruption
	// (EndedCodexTurn, EndedCopilotTurn), or the candidate settled leaf where
	// the harness writes no completion event (EndedClaudeTurn). It is not
	// evidence that the writer stopped.
	FinalTurn(maxBytes int64) (string, error)
	// Interrupted is the final turn when the execution's deadline stopped it
	// before it ended, and empty otherwise. Such a turn is never completed.
	Interrupted() string
	// Size is the number of native bytes the state carries.
	Size() int
	// Restore publishes the state in an owned, prepared native home, for a
	// destination workspace at workspace. It never replaces an existing
	// conversation file.
	Restore(home, workspace string, maxBytes int64) error
	// FinalText is the conversation's last answer, untrusted workload
	// output; empty when the harness recorded none. It validates the state
	// as FinalTurn does first, and returns that error for a state with
	// no such turn.
	FinalText(maxBytes int64) (string, error)
	// ValidateContinuity compares the state's native evidence of approved
	// instructions with the trusted launch's digest. A harness whose state
	// keeps no such evidence returns nil and says why in its method. The
	// digest's form is checked by checkpoint.ValidateContinuity for every
	// kind, not here.
	ValidateContinuity(instructionDigest string, maxBytes int64) error
}

// UnendedTurn is the turn a capture accepts although the conversation's
// journal records no end of it: none for a task, which must prove its result,
// AnyTurn for a fenced interactive visit, or the ID of a turn an earlier visit
// left interrupted, which nothing can still be running. The trusted side chooses
// it; the state never does (ADR 0101).
type UnendedTurn string

// AnyTurn accepts whatever turn the visit's end interrupted.
const AnyTurn UnendedTurn = "*"

// accepts reports whether the final turn may lack its end.
func (u UnendedTurn) accepts(turn string) bool {
	return turn != "" && (u == AnyTurn || string(u) == turn)
}

// capturedState returns a captured state as a ConversationState, and no
// state with an error. Its constraint makes a state type that lacks a method
// fail to compile at its registry capture.
func capturedState[S ConversationState](state S, err error) (ConversationState, error) {
	if err != nil {
		return nil, err
	}
	return state, nil
}
