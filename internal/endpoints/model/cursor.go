package model

import (
	"bytes"
	"encoding/json"
)

// cursor walks JSON in place. The checks on a request read a few fields of
// a body the sandbox shapes, and decoding that body into maps and slices
// costs up to 67 bytes of heap for each of its bytes. A cursor builds nothing,
// so a check holds only its own state for each level it is inside.
//
// It reads only JSON that json.Valid accepts, which also bounds its depth at
// the 10,000 levels encoding/json allows.
type cursor struct {
	data []byte
	at   int
}

// peek skips white space and returns the next byte, or 0 at the end.
func (c *cursor) peek() byte {
	for ; c.at < len(c.data); c.at++ {
		switch b := c.data[c.at]; b {
		case ' ', '\t', '\n', '\r':
		default:
			return b
		}
	}
	return 0
}

// enter steps into the next value when it opens with delimiter, '{' or '['.
func (c *cursor) enter(delimiter byte) bool {
	if c.peek() != delimiter {
		return false
	}
	c.at++
	return true
}

// next moves to the next member or element of the container last entered. At
// its end it steps out of the container and reports false. The caller reads
// or skips each value before it calls next again.
func (c *cursor) next() bool {
	if c.peek() == ',' {
		c.at++
	}
	switch c.peek() {
	case '}', ']':
		c.at++
		return false
	case 0:
		return false
	}
	return true
}

// key reads a member's name and leaves the cursor at its value.
func (c *cursor) key() []byte {
	name := unquote(c.skip())
	if c.peek() == ':' {
		c.at++
	}
	return name
}

// skip steps over the next value and returns its bytes, which share the
// cursor's memory.
func (c *cursor) skip() json.RawMessage {
	c.peek()
	start := c.at
	for depth := 0; ; {
		switch c.peek() {
		case 0:
			return c.data[start:c.at]
		case ',', ':':
			c.at++
			continue
		case '{', '[':
			depth++
			c.at++
		case '}', ']':
			depth--
			c.at++
		case '"':
			c.skipString()
		default:
			c.skipLiteral()
		}
		if depth <= 0 {
			return c.data[start:c.at]
		}
	}
}

// skipLiteral steps over a number, true, false or null.
func (c *cursor) skipLiteral() {
	for ; c.at < len(c.data); c.at++ {
		switch c.data[c.at] {
		case ' ', '\t', '\n', '\r', ',', ':', '{', '}', '[', ']', '"':
			return
		}
	}
}

func (c *cursor) skipString() {
	for c.at++; c.at < len(c.data); c.at++ {
		quote := bytes.IndexByte(c.data[c.at:], '"')
		if quote < 0 {
			c.at = len(c.data)
			return
		}
		// The quote ends the string unless an odd run of backslashes escapes it.
		run := c.data[c.at : c.at+quote]
		escapes := len(run) - len(bytes.TrimRight(run, `\`))
		c.at += quote
		if escapes%2 == 0 {
			c.at++
			return
		}
	}
}

// unquote decodes a JSON string as encoding/json does, without a copy when
// it is plain ASCII. It returns nil for any other value.
func unquote(raw json.RawMessage) []byte {
	if len(raw) < 2 || raw[0] != '"' {
		return nil
	}
	plain := raw[1 : len(raw)-1]
	for _, b := range plain {
		if b == '\\' || b >= 0x80 {
			var decoded string
			_ = json.Unmarshal(raw, &decoded)
			return []byte(decoded)
		}
	}
	return plain
}

// text decodes a JSON string and reports whether raw is one.
func text(raw json.RawMessage) (string, bool) {
	return string(unquote(raw)), len(raw) > 0 && raw[0] == '"'
}

// absent reports whether a field is missing or null, the only JSON value that
// starts with an n.
func absent(raw json.RawMessage) bool { return len(raw) == 0 || raw[0] == 'n' }

// isObject reports whether body is one JSON object.
func isObject(body []byte) bool {
	return (&cursor{data: body}).peek() == '{' && json.Valid(body)
}

// member is the value of an object's member and whether it has one. The name
// matches exactly, as a provider matches it. It is absent from any other value.
func member(object []byte, name string) (json.RawMessage, bool) {
	start, end := memberSpan(object, name)
	return object[start:end], end > 0
}

// memberSpan is where that value lies in object, or 0, 0.
func memberSpan(object []byte, name string) (start, end int) {
	c := cursor{data: object}
	if !c.enter('{') {
		return 0, 0
	}
	for c.next() {
		if string(c.key()) == name {
			c.peek()
			start = c.at
			c.skip()
			return start, c.at
		}
		c.skip()
	}
	return 0, 0
}
