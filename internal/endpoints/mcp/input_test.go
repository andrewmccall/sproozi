package mcp

import "testing"

func TestRemoteToolRequiresObjectArguments(t *testing.T) {
	for _, kind := range []string{"array", "string", ""} {
		if _, _, err := compileInput(map[string]any{"type": kind}); err == nil {
			t.Fatalf("non-object remote tool schema accepted: %q", kind)
		}
	}
}

// Only a policy's own restrictions are refused for a keyword their dialect
// ignores or that has no value. A server's tools stay available: the server
// checks its own schema.
func TestServerSchemasMayUseKeywordsTheirDialectIgnores(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	for _, schema := range []map[string]any{
		{"dependencies": map[string]any{"a": []any{"b"}}},
		{"properties": map[string]any{"v": map[string]any{"items": []any{true}, "additionalItems": false}}},
		{"properties": map[string]any{"v": map[string]any{"contentEncoding": "base64", "contentMediaType": "image/png"}}},
		{"properties": map[string]any{"v": map[string]any{"enum": nil, "pattern": ""}}},
		{"$schema": draft07, "dependentRequired": map[string]any{"a": []any{"b"}}},
		{"$schema": draft07, "properties": map[string]any{"v": map[string]any{"prefixItems": []any{true}}}},
	} {
		schema["type"] = "object"
		if _, _, err := compileInput(schema); err != nil {
			t.Errorf("refused the server schema %v: %v", schema, err)
		}
	}
}
