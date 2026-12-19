package mcppolicy_test

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"

	"github.com/andrewmccall/sproozi/internal/mcppolicy"
)

func TestDeclarativeArgumentScopeAcceptsOnlyApprovedValues(t *testing.T) {
	constraint, err := mcppolicy.Compile([]byte(`{"type":"object","required":["tenant","limit"],"properties":{"tenant":{"const":"home-ops"},"limit":{"type":"integer","minimum":1,"maximum":10}},"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	value, err := mcppolicy.DecodeObject([]byte(`{"tenant":"home-ops","limit":4}`))
	if err != nil || constraint.Validate(value) != nil {
		t.Fatalf("approved scope rejected: %v", err)
	}
	for _, raw := range []string{`{"tenant":"other","limit":4}`, `{"tenant":"home-ops","limit":11}`, `{"limit":4}`, `{"tenant":"home-ops","limit":4,"url":"https://other"}`} {
		value, err := mcppolicy.DecodeObject([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if constraint.Validate(value) == nil {
			t.Fatalf("out-of-scope arguments accepted: %s", raw)
		}
	}
}

func TestArgumentSchemasFailClosedForUnsupportedOrAmbiguousRestrictions(t *testing.T) {
	for _, raw := range []string{
		`{"type":"object","properties":{"tenant":{"allowedValues":["home-ops"]}}}`,
		`{"type":"object","properties":{"tenant":{"format":"hostname"}}}`,
		`{"type":"object","properties":{"tenant":{"$ref":"https://unapproved.example/schema"}}}`,
		`{"type":"object","type":"string"}`,
	} {
		if _, err := mcppolicy.Compile([]byte(raw)); err == nil {
			t.Fatalf("unsupported scope accepted: %s", raw)
		}
	}
	for _, raw := range []string{`{"tenant":"approved","tenant":"other"}`, `{"nested":{"tenant":"approved","tenant":"other"}}`, `{} {}`, `null`} {
		if _, err := mcppolicy.DecodeObject([]byte(raw)); err == nil {
			t.Fatal("ambiguous arguments accepted")
		}
	}
}

func TestNumbersCannotChangeMeaningDuringAuthorization(t *testing.T) {
	for _, raw := range []string{`{"id":9007199254740993}`, `{"id":1.0000000000000001}`, `{"id":1e-999999999}`} {
		if _, err := mcppolicy.DecodeObject([]byte(raw)); err == nil {
			t.Fatalf("rounded number accepted: %s", raw)
		}
		if _, err := mcppolicy.Compile([]byte(`{"const":` + raw + `}`)); err == nil {
			t.Fatalf("rounded policy number accepted: %s", raw)
		}
	}
	for _, raw := range []string{`{"id":9007199254740992}`, `{"id":0.1}`, `{"id":1e2}`} {
		if _, err := mcppolicy.DecodeObject([]byte(raw)); err != nil {
			t.Fatalf("supported number rejected: %s: %v", raw, err)
		}
	}
}

func TestSchemaEvaluationRejectsCyclesAndUnsupportedReferences(t *testing.T) {
	for _, raw := range []string{
		`{"type":"object","$ref":"#"}`,
		`{"$defs":{"node":{"properties":{"next":{"$ref":"#/$defs/node"}}}},"$ref":"#/$defs/node"}`,
		`{"$dynamicRef":"#node"}`,
		`{"$schema":"https://json-schema.org/draft/2019-09/schema"}`,
	} {
		if _, err := mcppolicy.Compile([]byte(raw)); err == nil {
			t.Fatalf("unsupported schema accepted: %s", raw)
		}
	}
	constraint, err := mcppolicy.Compile([]byte(`{"$defs":{"tenant":{"const":"home-ops"}},"properties":{"tenant":{"$ref":"#/$defs/tenant"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if constraint.Validate(map[string]any{"tenant": "other"}) == nil {
		t.Fatal("acyclic reference lost its restriction")
	}
}

func TestScopeErrorsNameTheToolAndKeyword(t *testing.T) {
	for _, tc := range []struct {
		scope api.MCPServerScope
		want  string
	}{
		{api.MCPServerScope{}, "no tools are listed"},
		{api.MCPServerScope{Tools: map[string]api.MCPToolScope{"bad name": {}}}, `invalid MCP tool name "bad name"`},
		{api.MCPServerScope{Tools: map[string]api.MCPToolScope{"ask_wiki_question": {Arguments: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","properties":{"repoName":{"type":"string","format":"uri"}}}`)}}}},
			`tool "ask_wiki_question" arguments: unsupported MCP schema restriction "format"`},
		{api.MCPServerScope{Tools: map[string]api.MCPToolScope{"t": {Arguments: &runtime.RawExtension{
			Raw: []byte(`{"type":"object","x-custom":true}`)}}}}, `unsupported MCP schema restriction "x-custom"`},
	} {
		if _, err := mcppolicy.CompileScope(tc.scope); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v, want %q", err, tc.want)
		}
	}
}

// Draft-07 ignores every keyword beside "$ref", so a restriction written
// there would be dropped. It is refused wherever it is, with the fix.
func TestDraft07RestrictionsBesideARefAreRefused(t *testing.T) {
	const definitions = `"definitions":{"s":{"type":"string"}}`
	for _, dialect := range []string{"http://json-schema.org/draft-07/schema#", "https://json-schema.org/draft-07/schema#"} {
		draft07 := `{"$schema":"` + dialect + `",`
		for name, tc := range map[string]struct{ schema, keyword string }{
			"property":         {`"properties":{"repo":{"$ref":"#/definitions/s","const":"org/app"}},` + definitions + `}`, "const"},
			"null const":       {`"properties":{"repo":{"$ref":"#/definitions/s","const":null}},` + definitions + `}`, "const"},
			"type":             {`"properties":{"repo":{"$ref":"#/definitions/s","type":"string"}},` + definitions + `}`, "type"},
			"empty enum":       {`"properties":{"repo":{"$ref":"#/definitions/s","enum":[]}},` + definitions + `}`, "enum"},
			"root":             {`"$ref":"#/definitions/s","required":["repo"],` + definitions + `}`, "required"},
			"root, boolean":    {`"$ref":"#/definitions/s","additionalProperties":false,` + definitions + `}`, "additionalProperties"},
			"inside a ref":     {`"properties":{"repo":{"$ref":"#/definitions/s","allOf":[{"const":"org/app"}]}},` + definitions + `}`, "allOf"},
			"definition":       {`"$ref":"#/definitions/a","definitions":{"a":{"$ref":"#/definitions/s","pattern":"^org/"},"s":{"type":"string"}}}`, "pattern"},
			"array items":      {`"properties":{"repos":{"items":{"$ref":"#/definitions/s","maxLength":9}}},` + definitions + `}`, "maxLength"},
			"item list":        {`"properties":{"repos":{"items":[{"$ref":"#/definitions/s","maxLength":9}]}},` + definitions + `}`, "maxLength"},
			"item list itself": {`"properties":{"repos":{"$ref":"#/definitions/s","items":[true]}},` + definitions + `}`, "items"},
			"dependency":       {`"dependencies":{"repo":{"$ref":"#/definitions/s","required":["org"]}},` + definitions + `}`, "required"},
			"dependencies":     {`"properties":{"repo":{"$ref":"#/definitions/s","dependencies":{"a":["b"]}}},` + definitions + `}`, "dependencies"},
			"not":              {`"not":{"$ref":"#/definitions/s","minLength":1},` + definitions + `}`, "minLength"},
			"nested dialect": {`"properties":{"repo":{"$schema":"https://json-schema.org/draft/2020-12/schema","$ref":"#/definitions/s",` +
				`"const":"org/app"}},` + definitions + `}`, "const"},
		} {
			_, err := mcppolicy.Compile([]byte(draft07 + tc.schema))
			if err == nil {
				t.Errorf("%s: a restriction beside $ref was accepted", name)
				continue
			}
			for _, want := range []string{`"` + tc.keyword + `"`, `"$ref"`, "draft-07", `"allOf"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %q does not name %s", name, err, want)
				}
			}
		}
	}
}

// What restricts nothing may stand beside a draft-07 "$ref", the allOf form
// the refusal names works, and draft 2020-12 applies both keywords.
func TestRestrictionsWithARefAreEnforced(t *testing.T) {
	const draft07 = `{"$schema":"http://json-schema.org/draft-07/schema#",`
	const definitions = `"definitions":{"s":{"type":"string"},"app":{"const":"org/app"}}`
	for name, schema := range map[string]string{
		"draft-07 allOf": draft07 + `"properties":{"repo":{"allOf":[{"$ref":"#/definitions/s"},{"const":"org/app"}]}},` + definitions + `}`,
		"draft-07 annotations": draft07 + `"properties":{"repo":{"$ref":"#/definitions/app","$comment":"c","title":"t","description":"d",` +
			`"default":"org/app","examples":["org/app"],"readOnly":true,"writeOnly":true}},` + definitions + `}`,
		"draft-07 root with definitions": draft07 + `"$id":"urn:limits","$ref":"#/definitions/limits","definitions":{"limits":` +
			`{"properties":{"repo":{"const":"org/app"}}}}}`,
		"draft-07 property named $ref": draft07 + `"properties":{"repo":{"const":"org/app"},"$ref":{"type":"string","maxLength":9}}}`,
		"default dialect":              `{"properties":{"repo":{"$ref":"#/definitions/s","const":"org/app"}},` + definitions + `}`,
		"draft 2020-12": `{"$schema":"https://json-schema.org/draft/2020-12/schema",` +
			`"properties":{"repo":{"$ref":"#/definitions/s","const":"org/app"}},` + definitions + `}`,
		"draft 2020-12 root, nested draft-07": `{"properties":{"repo":` + draft07 + `"$ref":"#/definitions/s","const":"org/app"}},` + definitions + `}`,
	} {
		constraint, err := mcppolicy.Compile([]byte(schema))
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)
			continue
		}
		if err := constraint.Validate(map[string]any{"repo": "org/app"}); err != nil {
			t.Errorf("%s: refused the approved value: %v", name, err)
		}
		if constraint.Validate(map[string]any{"repo": "evil/other"}) == nil {
			t.Errorf("%s: accepted a value outside the restriction", name)
		}
	}
}
