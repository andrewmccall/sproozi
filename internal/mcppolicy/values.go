package mcppolicy

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// The library splits these keywords into fields without a JSON name.
const (
	itemsKeyword        = "items"
	dependenciesKeyword = "dependencies"
)

// mayBeEmpty lists the keywords that null or "" does not turn into a lost
// restriction: const, which then allows only that value, and annotations.
var mayBeEmpty = []string{"const", "default", "examples", "$id", "$schema", "$comment", "title", "description",
	"deprecated", "readOnly", "writeOnly"}

// schemaKeywords holds the keywords with schemas in their value: true when
// names the user chose come first, as under "properties". It is read from the
// library's fields, so user values such as those of const are never schemas.
var schemaKeywords = func() map[string]bool {
	keywords := map[string]bool{itemsKeyword: false, dependenciesKeyword: true}
	schema := reflect.TypeFor[*jsonschema.Schema]()
	for _, field := range reflect.VisibleFields(schema.Elem()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch {
		case name == "-":
		case field.Type.Kind() == reflect.Map:
			keywords[name] = true
		case field.Type == schema, field.Type.Kind() == reflect.Slice && field.Type.Elem() == schema:
			keywords[name] = false
		}
	}
	return keywords
}()

// checkValues refuses a keyword that has no value in the decoded schema. The
// library treats null and "" as an absent keyword, so a blank "enum:" in YAML
// would allow every value. DecodeObject has bounded the depth.
func checkValues(schema any) error {
	object, _ := schema.(map[string]any) // Anything else has no keywords.
	for _, keyword := range slices.Sorted(maps.Keys(object)) {
		value := object[keyword]
		if (value == nil || value == "") && !slices.Contains(mayBeEmpty, keyword) {
			return fmt.Errorf("MCP schema restriction %q has no value; give it one or remove it", keyword)
		}
		named, ok := schemaKeywords[keyword]
		if !ok {
			continue
		}
		children, isList := value.([]any)
		if entries, isObject := value.(map[string]any); isObject && named {
			for _, name := range slices.Sorted(maps.Keys(entries)) {
				if entries[name] == nil {
					return fmt.Errorf("MCP schema restriction %q has no value for %q; give it one or remove it", keyword, name)
				}
				children = append(children, entries[name])
			}
		} else if !isList {
			children = []any{value}
		}
		for _, child := range children {
			if child == nil {
				return fmt.Errorf("MCP schema restriction %q has an entry with no value; give it one or remove it", keyword)
			}
			if err := checkValues(child); err != nil {
				return err
			}
		}
	}
	return nil
}
