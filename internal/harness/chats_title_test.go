package harness

import (
	"strings"
	"testing"
)

// A chat is called by the first thing the person asked in it, not by what the
// client itself says to the model as the person.
func TestChatTitleIsTheFirstPrompt(t *testing.T) {
	codex := func(text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}`
	}
	for kind, rows := range map[NativeKind][]string{
		NativeCodex: {`{"type":"session_meta","payload":{}}`, codex(`<environment_context>\n <cwd>/w</cwd>`),
			codex(`# AGENTS.md instructions for /w`), codex(`Fix the\nlogin\u001b[2J`), codex("second")},
		NativeClaude: {`{"type":"mode"}`, `{"type":"user","isMeta":true,"message":{"content":"caveat"}}`,
			`{"type":"user","message":{"content":"<command-name>/clear</command-name>"}}`,
			`{"type":"user","message":{"content":[{"type":"text","text":"Fix the\nlogin\u001b[2J"}]}}`,
			`{"type":"user","message":{"content":"second"}}`},
		NativeCopilot: {`{"type":"session.start","data":{}}`, `{"type":"user.message","data":{"content":"own","agentAuthored":true}}`,
			`{"type":"user.message","data":{"content":"Fix the\nlogin\u001b[2J"}}`, `{"type":"user.message","data":{"content":"second"}}`},
	} {
		h, err := Managed(kind)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.Chats.Title(strings.NewReader("not a row\n" + strings.Join(rows, "\n"))); got != "Fix the login?[2J" {
			t.Errorf("%s: %q", kind, got)
		}
		if got := h.Chats.Title(strings.NewReader(rows[0])); got != "" {
			t.Errorf("%s: a chat with no prompt is called %q", kind, got)
		}
	}
}
