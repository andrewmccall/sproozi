package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ValidateCodexContinuity validates the supported ended-turn shape and that no
// tool call of the last turn is without its result. It supplies no authority and
// is never evidence that every native/workspace writer stopped. It doesn't ask
// which instructions the conversation holds: one that an app started holds the
// app's, and the launch that resumes it supplies the approved ones
// (CodexRequirements).
func ValidateCodexContinuity(state CodexState, maxBytes int64) error {
	turn, _, err := EndedCodexTurn(state, maxBytes)
	if err != nil {
		return err
	}
	history, err := state.history()
	if err != nil {
		return err
	}
	err = validateCodexTools(history)
	if errors.Is(err, ErrCodexToolsPending) && turn == state.InterruptedTurn {
		// The deadline stopped the tool with its turn.
		return nil
	}
	return err
}

// ErrCodexToolsPending reports a tool call of the last turn with no result.
var ErrCodexToolsPending = errors.New("native tools remain pending")

// codexItem is the payload of a rollout row, as far as continuity reads it.
type codexItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
}

// CodexRequirements is the administrator's file that has Codex supply
// instructions to every conversation, whichever client starts it. It sets
// nothing else.
func CodexRequirements(instructions string) []byte {
	// A JSON string is a TOML one, except for DEL.
	text, _ := json.Marshal(instructions)
	return fmt.Appendf(nil, "additional_developer_instructions = %s\n", bytes.ReplaceAll(text, []byte{0x7f}, []byte(`\u007f`)))
}

func validateCodexTools(data []byte) error {
	pending := map[string]bool{}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			Type    string    `json:"type"`
			Payload codexItem `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil {
			// A row of another shape is no tool call: inspectCodexState checked that it is whole JSON.
			continue
		}
		p := row.Payload
		if row.Type == "response_item" {
			switch p.Type {
			case "function_call", "custom_tool_call":
				if p.CallID == "" {
					return fmt.Errorf("%w: native tool call has no identity", ErrStateRefused)
				}
				pending["response:"+p.CallID] = true
			case "function_call_output", "custom_tool_call_output":
				delete(pending, "response:"+p.CallID)
			}
		}
		if row.Type == "event_msg" {
			switch p.Type {
			case "task_started":
				// Nothing of the turn before still runs.
				clear(pending)
			case "exec_command_begin", "mcp_tool_call_begin", "patch_apply_begin":
				if p.CallID == "" {
					return fmt.Errorf("%w: native tool activity has no identity", ErrStateRefused)
				}
				pending["event:"+p.CallID] = true
			case "exec_command_end", "mcp_tool_call_end", "patch_apply_end":
				delete(pending, "event:"+p.CallID)
			}
		}
	}
	if len(pending) > 0 {
		return ErrCodexToolsPending
	}
	return nil
}
