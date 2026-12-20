package workspace

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// A name is any bytes to Linux and to Git, but JSON holds only UTF-8. The manifest has
// each with its other bytes as %XX, and % itself as %25.

func encodeName(name string) string {
	if utf8.ValidString(name) && !strings.Contains(name, "%") {
		return name
	}
	var out strings.Builder
	for i := 0; i < len(name); {
		r, n := utf8.DecodeRuneInString(name[i:])
		if r == '%' || r == utf8.RuneError && n == 1 {
			_, _ = fmt.Fprintf(&out, "%%%02X", name[i])
		} else {
			out.WriteString(name[i : i+n])
		}
		i += n
	}
	return out.String()
}

// decodeName is the name that encodeName encoded, and refuses anything it never writes.
func decodeName(text string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '%' {
			out.WriteByte(text[i])
			continue
		}
		var b byte
		if i+2 >= len(text) {
			return "", errors.New("workspace: invalid name")
		}
		if _, err := fmt.Sscanf(text[i+1:i+3], "%02X", &b); err != nil {
			return "", errors.New("workspace: invalid name")
		}
		out.WriteByte(b)
		i += 2
	}
	name := out.String()
	if encodeName(name) != text {
		return "", errors.New("workspace: invalid name")
	}
	return name, nil
}

// named is m with each name that it holds changed by change.
func (m stored) named(change func(string) (string, error)) (stored, error) {
	refs, files := make([]storedRef, len(m.Refs)), make([]workingFile, len(m.Files))
	copy(refs, m.Refs)
	copy(files, m.Files)
	m.Refs, m.Files = refs, files
	all := []*string{&m.Branch, &m.Exclude}
	for i := range refs {
		all = append(all, &refs[i].Name)
	}
	for i := range files {
		all = append(all, &files[i].Path)
	}
	for _, name := range all {
		var err error
		if *name, err = change(*name); err != nil {
			return m, err
		}
	}
	return m, nil
}
