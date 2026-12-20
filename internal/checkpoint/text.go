package checkpoint

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// printable is text that an agent could have chosen, for a person's terminal: one
// line of at most max bytes, without control or formatting characters.
func printable(text string, max int) string {
	var out strings.Builder
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			space = out.Len() > 0
			continue
		}
		if r == utf8.RuneError || !unicode.IsGraphic(r) {
			r = '?'
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		if out.Len()+utf8.RuneLen(r) > max-len("...") {
			return out.String() + "..."
		}
		out.WriteRune(r)
	}
	return out.String()
}

// portable replaces the characters that a saved chat file's name can't have.
func portable(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '\\' || r == utf8.RuneError || !unicode.IsGraphic(r) {
			return '_'
		}
		return r
	}, name)
}
