package harness

import (
	"bufio"
	"encoding/json"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"unicode"
)

// Chats says which files of a harness's native home hold its conversations. A
// saved session holds those files and nothing else of the home, which also has
// settings, hooks, memory, sign-ins and databases. Each client rebuilds its list
// of conversations from them.
type Chats struct {
	// Roots are the files and directories that hold them.
	Roots []string
	// Files match the whole path of each, below the home and with slashes. Their
	// group "chat" is the conversation the file belongs to, and a path without
	// one belongs to all of them. The group "part" is the file's own ID, if it has
	// one.
	Files []*regexp.Regexp
	// Continues reads, from a conversation's first row, the part or conversation
	// whose file it goes on from. Nil when each holds all of its own rows.
	Continues func(row []byte) string
	// Others reports, from its first row, a conversation that no person opened, such as
	// a subagent's. Nil when the files' names already tell.
	Others func(row []byte) bool
	// Prompt reads what the person asked from a row that holds a prompt of theirs,
	// and nothing from any other.
	Prompt func(row []byte) string
}

// declared reports that a harness says where its conversations are.
func (c Chats) declared() bool { return len(c.Roots) != 0 && len(c.Files) != 0 && c.Prompt != nil }

// personRole is how every client names the person in its rows.
const personRole = "user"

const (
	maxTitle     = 60
	maxTitleRows = 1 << 20
)

// Title is how a conversation began, from its rows: the first prompt, cut short. It
// is empty for one with no prompt near its start.
func (c Chats) Title(rows io.Reader) string {
	from := bufio.NewReader(io.LimitReader(rows, maxTitleRows))
	for {
		row, err := from.ReadBytes('\n')
		if title := Printable(c.Prompt(row), maxTitle); title != "" {
			return title
		}
		if err != nil {
			return ""
		}
	}
}

const chatID = `(?P<chat>[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`

func chatFiles(patterns ...string) []*regexp.Regexp {
	files := make([]*regexp.Regexp, len(patterns))
	for i, pattern := range patterns {
		files[i] = regexp.MustCompile(`^(?:` + pattern + `)$`)
	}
	return files
}

var codexChats = Chats{
	Roots: []string{"sessions", "archived_sessions", "session_index.jsonl"},
	Files: chatFiles(
		`(?:sessions/[0-9]{4}/[0-9]{2}/[0-9]{2}|archived_sessions)/rollout-[0-9T-]+-`+chatID+
			`(?:_(?P<part>[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}))?\.jsonl`,
		`session_index\.jsonl`),
	Continues: func(row []byte) string { return codexMetaOf(row).Base.ThreadID },
	Others:    func(row []byte) bool { m := codexMetaOf(row); return m.ID != "" && m.kind() != CodexPerson },
	Prompt:    codexPrompt,
}

// codexPrompt leaves out what Codex itself says to the model as the person, such
// as its <environment_context> and the project's instructions.
func codexPrompt(line []byte) string {
	var row struct {
		Type    string `json:"type"`
		Payload struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &row) != nil || row.Type != "response_item" || row.Payload.Type != "message" || row.Payload.Role != personRole {
		return ""
	}
	for _, c := range row.Payload.Content {
		if text := strings.TrimSpace(c.Text); text != "" && text[0] != '<' && !strings.HasPrefix(text, "# AGENTS.md") {
			return text
		}
	}
	return ""
}

// The directory beside a transcript also holds no settings. The one named memory
// beside all of them does hold instructions, and stays behind.
var claudeChats = Chats{
	Roots: []string{"projects"},
	Files: chatFiles(
		`projects/[A-Za-z0-9-]+/`+chatID+`\.jsonl`,
		`projects/[A-Za-z0-9-]+/`+chatID+`/(?:custom-title\.json|subagents/.+|tool-results/.+)`),
	Prompt: claudePrompt,
}

func claudePrompt(line []byte) string {
	var row journalRow
	if json.Unmarshal(line, &row) != nil || row.text("type") != claudeUser || row.flag("isMeta") ||
		row.flag("isSidechain") || row.flag("isCompactSummary") {
		return ""
	}
	for _, block := range claudeBlocks(row) {
		if text := strings.TrimSpace(block.Text); block.Type == claudeText && text != "" && text[0] != '<' {
			return text
		}
	}
	return ""
}

var copilotChats = Chats{
	Roots: []string{"session-state"},
	Files: chatFiles(`session-state/` + chatID +
		`/(?:events\.jsonl|workspace\.yaml|plan\.md|(?:checkpoints|files|research)/.+)`),
	Prompt: func(line []byte) string {
		var row journalRow
		if json.Unmarshal(line, &row) != nil || row.text("type") != copilotUserMessage || !copilotPersonPrompt(row.object("data")) {
			return ""
		}
		return row.object("data").text("content")
	},
}

// maxChatPath bounds the path of a file, which the agent chooses in part.
const maxChatPath = 1024

// LongChat reports the conversation that the file at path would belong to if its path
// were not longer than one may be.
func (c Chats) LongChat(path string) (string, bool) {
	if len(path) <= maxChatPath {
		return "", false
	}
	chat, _, ok := c.Chat(strings.TrimRight(strings.ToValidUTF8(path[:maxChatPath], ""), "/"))
	return chat, ok
}

// Chat reports the conversation that the file at path belongs to, and the file's
// own ID, or that no file of a conversation has that path.
func (c Chats) Chat(path string) (chat, part string, ok bool) {
	if len(path) > maxChatPath || !fs.ValidPath(path) || strings.ContainsFunc(path, func(r rune) bool {
		return r == '\\' || r == unicode.ReplacementChar || !unicode.IsGraphic(r)
	}) {
		return "", "", false
	}
	for _, pattern := range c.Files {
		if match := pattern.FindStringSubmatch(path); match != nil {
			for i, name := range pattern.SubexpNames() {
				switch name {
				case "chat":
					chat = match[i]
				case "part":
					part = match[i]
				}
			}
			return chat, part, true
		}
	}
	return "", "", false
}
