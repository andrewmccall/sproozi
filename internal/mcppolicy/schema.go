// Package mcppolicy validates declarative argument restrictions at admission
// and at the remote MCP request boundary. It does not infer service semantics.
package mcppolicy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
)

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

type Constraint struct {
	raw      json.RawMessage
	resolved *jsonschema.Resolved
}

// Compile rejects unsupported restrictions instead of silently ignoring them.
// Remote references, format assertions and defaults are not policy mechanisms.
func Compile(raw []byte) (*Constraint, error) {
	if len(raw) == 0 || len(raw) > 32<<10 {
		return nil, fmt.Errorf("MCP argument schema exceeds bounds")
	}
	object, err := DecodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("MCP argument schema must be an unambiguous object")
	}
	// Before the library parses the schema, which loses these.
	if err := checkValues(object); err != nil {
		return nil, err
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("invalid MCP argument schema")
	}
	if err := CheckSchema(&schema); err != nil {
		return nil, err
	}
	// The root's dialect governs the whole schema, nested "$schema" included.
	draft07 := strings.Contains(schema.Schema, "draft-07")
	if err := checkKeywords(&schema, draft07, 0); err != nil {
		return nil, err
	}
	resolved, err := schema.Resolve(nil) // No remote loader and no defaults.
	if err != nil {
		return nil, fmt.Errorf("unsupported MCP argument schema")
	}
	return &Constraint{raw: bytes.Clone(raw), resolved: resolved}, nil
}

func (c *Constraint) Validate(value any) error { return c.resolved.Validate(value) }
func (c *Constraint) Schema() json.RawMessage  { return bytes.Clone(c.raw) }

// CompileScope is shared by admission and the live gateway boundary.
func CompileScope(scope api.MCPServerScope) (map[string]*Constraint, error) {
	if len(scope.Tools) == 0 {
		return nil, fmt.Errorf("no tools are listed; name each approved tool under tools")
	}
	if len(scope.Tools) > 128 {
		return nil, fmt.Errorf("%d tools are listed; at most 128 are supported", len(scope.Tools))
	}
	result := make(map[string]*Constraint, len(scope.Tools))
	for name, rule := range scope.Tools {
		if !toolName.MatchString(name) {
			return nil, fmt.Errorf("invalid MCP tool name %q; use 1 to 128 letters, digits, '_', '.' and '-'", name)
		}
		var constraint *Constraint
		if rule.Arguments != nil {
			var err error
			constraint, err = Compile(rule.Arguments.Raw)
			if err != nil {
				return nil, fmt.Errorf("tool %q arguments: %w", name, err)
			}
		}
		result[name] = constraint
	}
	return result, nil
}

// DecodeObject parses once so the validated and forwarded values agree. Reject
// duplicate keys and excessive nesting, including within arrays and objects.
func DecodeObject(raw []byte) (map[string]any, error) {
	if len(raw) == 0 || len(raw) > 64<<10 {
		return nil, fmt.Errorf("MCP JSON exceeds bounds")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := inspect(d, 0); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("MCP JSON has trailing data")
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return nil, fmt.Errorf("MCP arguments must be an object")
	}
	return value, nil
}

func inspect(d *json.Decoder, depth int) error {
	if depth > 32 {
		return fmt.Errorf("MCP JSON nesting exceeds bounds")
	}
	token, err := d.Token()
	if err != nil {
		return fmt.Errorf("invalid MCP JSON")
	}
	if number, ok := token.(json.Number); ok {
		// The schema library uses float64. Reject values whose decimal meaning
		// would change when decoded and forwarded, including rounded IDs.
		value, err := number.Float64()
		if err != nil || len(number.String()) > 128 {
			return fmt.Errorf("MCP number exceeds supported precision")
		}
		normalized, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("MCP number exceeds supported precision")
		}
		// Avoid constructing a huge rational for an underflowed exponent.
		if value == 0 {
			for _, digit := range strings.Split(strings.ToLower(number.String()), "e")[0] {
				if digit >= '1' && digit <= '9' {
					return fmt.Errorf("MCP number exceeds supported precision")
				}
			}
		} else {
			original, ok := new(big.Rat).SetString(number.String())
			roundTrip, valid := new(big.Rat).SetString(string(normalized))
			if !ok || !valid || original.Cmp(roundTrip) != 0 {
				return fmt.Errorf("MCP number exceeds supported precision")
			}
		}
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			if err != nil {
				return fmt.Errorf("invalid MCP JSON")
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return fmt.Errorf("duplicate or invalid MCP JSON key")
			}
			seen[name] = true
		}
		if err := inspect(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

// Traverse schema-valued fields using the library's own data structure, rather
// than maintain a second list of JSON Schema keywords or accidentally inspect
// user values within const/enum as schemas.
func checkKeywords(s *jsonschema.Schema, draft07 bool, depth int) error {
	if s == nil {
		return nil
	}
	if depth > 32 {
		return fmt.Errorf("MCP argument schema nesting exceeds bounds")
	}
	if keyword := unsupportedKeyword(s); keyword != "" {
		return fmt.Errorf("unsupported MCP schema restriction %q; argument schemas cannot use format assertions, "+
			"content schemas, vocabularies or unknown keywords", keyword)
	}
	if draft07 && s.Ref != "" {
		if keyword := besideRef(s); keyword != "" {
			return fmt.Errorf("MCP schema restriction %q beside \"$ref\" has no effect in draft-07; wrap both in \"allOf\", "+
				"as in {\"allOf\": [{\"$ref\": ...}, {%q: ...}]}", keyword, keyword)
		}
	}
	if err := ignoredKeyword(s, draft07); err != nil {
		return err
	}
	for _, child := range schemaChildren(s) {
		if err := checkKeywords(child, draft07, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// unsupportedKeyword names the first keyword in s that policies cannot use.
func unsupportedKeyword(s *jsonschema.Schema) string {
	switch {
	case s.Format != "":
		return "format"
	case s.ContentSchema != nil:
		return "contentSchema"
	case len(s.Vocabulary) != 0:
		return "$vocabulary"
	case len(s.Extra) != 0:
		keys := make([]string, 0, len(s.Extra))
		for key := range s.Extra {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return keys[0]
	}
	return ""
}

// ignoredKeyword refuses the first keyword in s that the validator skips, for
// the schema's dialect or for want of the keyword it depends on, so that its
// restriction is not lost, and names what to write instead. Empty values
// restrict nothing and may stay.
func ignoredKeyword(s *jsonschema.Schema, draft07 bool) error {
	dialect := "draft 2020-12"
	if draft07 {
		dialect = "draft-07"
	}
	for _, k := range []struct {
		ignored          bool
		keyword, instead string
	}{
		{!draft07 && len(s.DependencyStrings)+len(s.DependencySchemas) != 0, dependenciesKeyword,
			`use "dependentRequired" for lists of names and "dependentSchemas" for schemas`},
		{!draft07 && len(s.ItemsArray) != 0, itemsKeyword,
			`write the list as "prefixItems", and "additionalItems" as "items"`},
		{!draft07 && restricts(s.AdditionalItems), "additionalItems",
			`use "items", which applies to the items after "prefixItems"`},
		{draft07 && len(s.DependentRequired) != 0, "dependentRequired", `use "dependencies"`},
		{draft07 && len(s.DependentSchemas) != 0, "dependentSchemas", `use "dependencies"`},
		{draft07 && len(s.PrefixItems) != 0, "prefixItems",
			`write the list as "items", and the schema for later items as "additionalItems"`},
		{s.ContentEncoding != "", "contentEncoding", `use "pattern" to restrict the text`},
		{s.ContentMediaType != "", "contentMediaType", `use "pattern" to restrict the text`},
		{draft07 && restricts(s.AdditionalItems) && s.ItemsArray == nil, "additionalItems",
			`it applies only after a list in "items"; write "items" as a list, or drop it and use "items" for every item`},
		{s.MinContains != nil && *s.MinContains > 0 && s.Contains == nil, "minContains", `it needs "contains"`},
		{s.MaxContains != nil && s.Contains == nil, "maxContains", `it needs "contains"`},
		{restricts(s.Then) && s.If == nil, "then", `it needs "if"`},
		{restricts(s.Else) && s.If == nil, "else", `it needs "if"`},
	} {
		if k.ignored {
			return fmt.Errorf("MCP schema restriction %q has no effect in %s; %s", k.keyword, dialect, k.instead)
		}
	}
	return nil
}

// restricts reports whether s is present and more than true or {}.
func restricts(s *jsonschema.Schema) bool { return s != nil && !reflect.ValueOf(*s).IsZero() }

// besideRef names the first keyword in s that restricts a value beside
// "$ref". Draft-07 ignores it, so the restriction would be lost. Annotations,
// identifiers and definitions restrict nothing.
func besideRef(s *jsonschema.Schema) string {
	rest := *s
	rest.Ref, rest.ID, rest.Schema, rest.Comment = "", "", "", ""
	rest.Defs, rest.Definitions = nil, nil
	rest.Title, rest.Description, rest.Default, rest.Examples = "", "", nil, nil
	rest.Deprecated, rest.ReadOnly, rest.WriteOnly = false, false, false
	// The library splits these keywords into fields without a JSON name.
	switch {
	case rest.Type != "" || rest.Types != nil:
		return "type"
	case rest.Items != nil || rest.ItemsArray != nil:
		return itemsKeyword
	case rest.DependencySchemas != nil || rest.DependencyStrings != nil:
		return dependenciesKeyword
	}
	v := reflect.ValueOf(rest)
	for i := range v.NumField() {
		if !v.Field(i).IsZero() {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			return name
		}
	}
	return ""
}
