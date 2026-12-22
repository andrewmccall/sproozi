package savedsession

import (
	"errors"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// WriteConversation puts the files of a captured conversation into a native home, for
// the workspace that they were captured from.
func WriteConversation(home string, state harness.ConversationState) error {
	switch s := state.(type) {
	case *harness.CodexState:
		return WriteConversation(home, *s)
	case harness.CodexState:
		err := testutil.WriteUnder(home, s.Path, s.Rollout)
		for _, base := range s.Bases {
			err = errors.Join(err, testutil.WriteUnder(home, base.Path, base.Rollout))
		}
		return err
	case harness.ClaudeState:
		return testutil.WriteUnder(home, s.Path, s.Transcript)
	case harness.CopilotState:
		name, err := harness.CopilotEventsPath(s.ThreadID)
		if err != nil {
			return err
		}
		return testutil.WriteUnder(home, name, s.Events)
	}
	return errors.New("no conversation to write")
}
