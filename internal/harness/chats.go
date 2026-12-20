package harness

import (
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
}

// The directory beside a transcript also holds no settings. The one named memory
// beside all of them does hold instructions, and stays behind.
var claudeChats = Chats{
	Roots: []string{"projects"},
	Files: chatFiles(
		`projects/[A-Za-z0-9-]+/`+chatID+`\.jsonl`,
		`projects/[A-Za-z0-9-]+/`+chatID+`/(?:custom-title\.json|subagents/.+|tool-results/.+)`),
}

var copilotChats = Chats{
	Roots: []string{"session-state"},
	Files: chatFiles(`session-state/` + chatID +
		`/(?:events\.jsonl|workspace\.yaml|plan\.md|(?:checkpoints|files|research)/.+)`),
}

// maxChatPath bounds the path of a file, which the agent chooses in part.
const maxChatPath = 1024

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
