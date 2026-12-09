// Package strictjson decodes a JSON document only when it has one reading.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode"
	"unicode/utf8"
)

// Decode decodes data, which must be exactly one JSON value, into target. It
// refuses what encoding/json would quietly resolve: an object that repeats a
// key, including a key that differs only by case (encoding/json matches a
// struct field regardless of case and keeps the later key), nesting deeper
// than maxDepth, trailing data and a field target does not have.
func Decode(data []byte, maxDepth int, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := uniqueKeys(d, maxDepth); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing data after the JSON value")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

func uniqueKeys(d *json.Decoder, depth int) error {
	if depth < 0 {
		return errors.New("JSON nesting exceeds its limit")
	}
	tok, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	keys := map[string]bool{}
	for d.More() {
		if delim == '{' {
			tok, err = d.Token()
			if err != nil {
				return err
			}
			key := fold(tok.(string))
			if keys[key] {
				return fmt.Errorf("JSON key %q repeats", tok)
			}
			keys[key] = true
		}
		if err = uniqueKeys(d, depth-1); err != nil {
			return err
		}
	}
	_, err = d.Token() // closing delimiter
	return err
}

// fold maps key to the smallest rune of each rune's case-folding set, as
// encoding/json does when it matches a field, so two keys fold alike exactly
// when encoding/json would match them to the same field.
func fold(key string) string {
	out := make([]byte, 0, len(key))
	for _, r := range key {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		out = utf8.AppendRune(out, least)
	}
	return string(out)
}
