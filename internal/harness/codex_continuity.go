package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ValidateCodexContinuity validates the supported ended-turn shape, initial
// approved developer block and that no tool call of the last turn is without its
// result. It supplies no authority and is never evidence that every
// native/workspace writer stopped.
func ValidateCodexContinuity(state CodexState, instructionDigest string, maxBytes int64) error {
	turn, _, err := EndedCodexTurn(state, maxBytes)
	if err != nil {
		return err
	}
	history, err := state.history()
	if err != nil {
		return err
	}
	err = validateCodexToolsAndInstructions(history, instructionDigest)
	if errors.Is(err, errCodexToolsPending) && turn == state.InterruptedTurn {
		// The deadline stopped the tool with its turn.
		return nil
	}
	return err
}

// errCodexToolsPending reports a tool call with no result.
var errCodexToolsPending = errors.New("native tools remain pending")

const codexMessage = "message"

// codexItem is the payload of a rollout row, as far as continuity reads it.
type codexItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	CallID  string `json:"call_id"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
}

// shellNote reports a message Codex writes for a "!" command the user ran:
// its output, as a user message, or the note that it was interrupted.
// Neither is a prompt, so before the first model turn neither ends the
// initial block nor calls for approved instructions.
func (p codexItem) shellNote() bool {
	if p.Type != codexMessage || len(p.Content) != 1 {
		return false
	}
	text := p.Content[0].Text
	return p.Role == claudeUser && strings.HasPrefix(text, "<user_shell_command>") ||
		p.Role == "developer" && strings.HasPrefix(text, "<turn_aborted>")
}

// codexInstructions looks for the approved instructions Codex writes at its
// first model turn, before any prompt. A rollout of "!" commands alone has
// made no model turn and holds none; the launch that resumes it supplies them.
type codexInstructions struct {
	digest                   string
	found, prompted          bool
	shellCommand, modelInput bool
}

func (i *codexInstructions) item(p codexItem) {
	if p.shellNote() {
		i.shellCommand = true
		return
	}
	i.modelInput = true
	if p.Type != codexMessage {
		return
	}
	if p.Role == "developer" && !i.prompted {
		for _, c := range p.Content {
			if fmt.Sprintf("%x", sha256.Sum256([]byte(c.Text))) == i.digest {
				i.found = true
			}
		}
	}
	if p.Role == claudeUser || p.Role == "assistant" {
		i.prompted = true
	}
}

// approved reports the approved instructions, or a rollout that needs none.
func (i *codexInstructions) approved() bool {
	return i.found || i.shellCommand && !i.modelInput
}

func validateCodexToolsAndInstructions(data []byte, digest string) error {
	pending := map[string]bool{}
	instructions := codexInstructions{digest: digest}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			Type    string    `json:"type"`
			Payload codexItem `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil {
			// A row of another shape is no tool call and no instruction:
			// inspectCodexState checked that it is whole JSON.
			continue
		}
		p := row.Payload
		if row.Type == "response_item" {
			instructions.item(p)
			switch p.Type {
			case "function_call", "custom_tool_call":
				if p.CallID == "" {
					return errors.New("native tool call has no identity")
				}
				pending["response:"+p.CallID] = true
			case "function_call_output", "custom_tool_call_output":
				delete(pending, "response:"+p.CallID)
			}
		}
		if row.Type == "turn_context" {
			instructions.modelInput = true
		}
		if row.Type == "event_msg" {
			switch p.Type {
			case "task_started":
				// Nothing of the turn before still runs.
				clear(pending)
			case "exec_command_begin", "mcp_tool_call_begin", "patch_apply_begin":
				if p.CallID == "" {
					return errors.New("native tool activity has no identity")
				}
				pending["event:"+p.CallID] = true
			case "exec_command_end", "mcp_tool_call_end", "patch_apply_end":
				delete(pending, "event:"+p.CallID)
			}
		}
	}
	if !instructions.approved() {
		return errors.New("native initial instructions do not match trusted launch")
	}
	if len(pending) > 0 {
		return errCodexToolsPending
	}
	return nil
}
