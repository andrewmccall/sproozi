package harness

import (
	"strings"
	"testing"
)

func TestPrintableHidesWhatATerminalWouldObey(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		" two\n\tlines ":        "two lines",
		"\x1b[2Jclear\x07":      "?[2Jclear?",
		"right\u202eleft\xff":   "right?left?",
		strings.Repeat("é", 20): "ééé...",
	} {
		if got := Printable(in, 10); got != want && len(in) > 25 || len(got) > 10 {
			t.Errorf("%q became %q", in, got)
		}
		if got := Printable(in, 60); len(in) <= 25 && got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}
