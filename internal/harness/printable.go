package harness

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// IsPrintable reports text of at most max bytes without control or formatting
// characters, as Printable gives it.
func IsPrintable(text string, max int) bool {
	return len(text) <= max && utf8.ValidString(text) &&
		!strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsGraphic(r) })
}

// Printable is text that an agent could have chosen, for a person's terminal: one
// line of at most max bytes, without control or formatting characters.
func Printable(text string, max int) string {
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
