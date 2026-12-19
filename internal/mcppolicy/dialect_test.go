package mcppolicy_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/andrewmccall/sproozi/internal/mcppolicy"
)

const (
	draft07Dialect = "http://json-schema.org/draft-07/schema#"
	draft2020      = "https://json-schema.org/draft/2020-12/schema"
)

// keywordCase restricts the argument "v" with one keyword. Compile refuses the
// keyword, or the policy accepts good and refuses bad. A refusal names what to
// write instead, or is "refused" when nothing replaces the keyword.
type keywordCase struct {
	schema, good, bad  string
	draft07, draft2020 string
}

const refused = "refused"

var keywordCases = map[string]keywordCase{
	"$ref":        {schema: `{"$ref":"#/$defs/one"}`, good: `1`, bad: `2`},
	"$defs":       {schema: `{"$ref":"#/$defs/one"}`, good: `1`, bad: `2`},
	"definitions": {schema: `{"$ref":"#/definitions/one"}`, good: `1`, bad: `2`},

	"$anchor":        {schema: `{"$anchor":"a","const":1}`, bad: `2`, draft07: refused, draft2020: refused},
	"$dynamicAnchor": {schema: `{"$dynamicAnchor":"a","const":1}`, bad: `2`, draft07: refused, draft2020: refused},
	"$dynamicRef":    {schema: `{"$dynamicRef":"#/$defs/one"}`, bad: `2`, draft07: refused, draft2020: refused},
	"$vocabulary":    {schema: `{"$vocabulary":{"urn:v":true}}`, bad: `2`, draft07: `"$vocabulary"`, draft2020: `"$vocabulary"`},

	"type":             {schema: `{"type":"string"}`, good: `"a"`, bad: `1`},
	"type list":        {schema: `{"type":["string","null"]}`, good: `null`, bad: `1`},
	"enum":             {schema: `{"enum":["a","b"]}`, good: `"a"`, bad: `"c"`},
	"const":            {schema: `{"const":"a"}`, good: `"a"`, bad: `"b"`},
	"multipleOf":       {schema: `{"multipleOf":2}`, good: `4`, bad: `3`},
	"minimum":          {schema: `{"minimum":2}`, good: `2`, bad: `1`},
	"maximum":          {schema: `{"maximum":2}`, good: `2`, bad: `3`},
	"exclusiveMinimum": {schema: `{"exclusiveMinimum":2}`, good: `3`, bad: `2`},
	"exclusiveMaximum": {schema: `{"exclusiveMaximum":2}`, good: `1`, bad: `2`},
	"minLength":        {schema: `{"minLength":2}`, good: `"ab"`, bad: `"a"`},
	"maxLength":        {schema: `{"maxLength":2}`, good: `"ab"`, bad: `"abc"`},
	"pattern":          {schema: `{"pattern":"^org/"}`, good: `"org/app"`, bad: `"evil/app"`},

	"prefixItems": {schema: `{"prefixItems":[{"const":1}]}`, good: `[1]`, bad: `[2]`, draft07: `"items"`},
	"items":       {schema: `{"items":{"const":1}}`, good: `[1,1]`, bad: `[1,2]`},
	"items list":  {schema: `{"items":[{"const":1}]}`, good: `[1]`, bad: `[2]`, draft2020: `"prefixItems"`},
	"additionalItems": {schema: `{"items":[true],"additionalItems":false}`, good: `[1]`, bad: `[1,2]`,
		draft2020: `"prefixItems"`},
	"additionalItems beside one schema": {schema: `{"items":{"const":1},"additionalItems":{"const":2}}`, bad: `[1]`,
		draft07: `"items" as a list`, draft2020: `"items"`},
	"additionalItems alone": {schema: `{"additionalItems":false}`, bad: `[1]`,
		draft07: `"items"`, draft2020: `"items"`},
	"minItems":          {schema: `{"minItems":1}`, good: `[1]`, bad: `[]`},
	"maxItems":          {schema: `{"maxItems":1}`, good: `[1]`, bad: `[1,2]`},
	"uniqueItems":       {schema: `{"uniqueItems":true}`, good: `[1,2]`, bad: `[1,1]`},
	"contains":          {schema: `{"contains":{"const":1}}`, good: `[2,1]`, bad: `[2]`},
	"minContains":       {schema: `{"contains":{"const":1},"minContains":2}`, good: `[1,1]`, bad: `[1]`},
	"maxContains":       {schema: `{"contains":{"const":1},"maxContains":1}`, good: `[1]`, bad: `[1,1]`},
	"minContains alone": {schema: `{"minContains":2}`, bad: `[1]`, draft07: `"contains"`, draft2020: `"contains"`},
	"maxContains alone": {schema: `{"maxContains":1}`, bad: `[1,1]`, draft07: `"contains"`, draft2020: `"contains"`},
	"unevaluatedItems": {schema: `{"contains":{"const":1},"unevaluatedItems":false}`, good: `[1]`,
		bad: `[1,2]`},

	"minProperties":        {schema: `{"minProperties":1}`, good: `{"a":1}`, bad: `{}`},
	"maxProperties":        {schema: `{"maxProperties":1}`, good: `{"a":1}`, bad: `{"a":1,"b":1}`},
	"required":             {schema: `{"required":["a"]}`, good: `{"a":1}`, bad: `{}`},
	"properties":           {schema: `{"properties":{"a":{"const":1}}}`, good: `{"a":1}`, bad: `{"a":2}`},
	"patternProperties":    {schema: `{"patternProperties":{"^a":{"const":1}}}`, good: `{"ab":1}`, bad: `{"ab":2}`},
	"additionalProperties": {schema: `{"properties":{"a":true},"additionalProperties":false}`, good: `{"a":1}`, bad: `{"b":1}`},
	"propertyNames":        {schema: `{"propertyNames":{"const":"a"}}`, good: `{"a":1}`, bad: `{"b":1}`},
	"unevaluatedProperties": {schema: `{"allOf":[{"properties":{"a":true}}],"unevaluatedProperties":false}`,
		good: `{"a":1}`, bad: `{"b":1}`},
	"dependencies": {schema: `{"dependencies":{"a":["b"]}}`, good: `{"a":1,"b":1}`, bad: `{"a":1}`,
		draft2020: `"dependentRequired"`},
	"dependencies schema": {schema: `{"dependencies":{"a":{"required":["b"]}}}`, good: `{"a":1,"b":1}`, bad: `{"a":1}`,
		draft2020: `"dependentSchemas"`},
	"dependentRequired": {schema: `{"dependentRequired":{"a":["b"]}}`, good: `{"a":1,"b":1}`, bad: `{"a":1}`,
		draft07: `"dependencies"`},
	"dependentSchemas": {schema: `{"dependentSchemas":{"a":{"required":["b"]}}}`, good: `{"a":1,"b":1}`, bad: `{"a":1}`,
		draft07: `"dependencies"`},

	"allOf": {schema: `{"allOf":[{"const":1}]}`, good: `1`, bad: `2`},
	"anyOf": {schema: `{"anyOf":[{"const":1}]}`, good: `1`, bad: `2`},
	"oneOf": {schema: `{"oneOf":[{"const":1}]}`, good: `1`, bad: `2`},
	"not":   {schema: `{"not":{"const":2}}`, good: `1`, bad: `2`},
	"if":    {schema: `{"if":{"type":"string"},"then":{"const":"a"}}`, good: `1`, bad: `"b"`},
	"then":  {schema: `{"if":{"type":"string"},"then":{"const":"a"}}`, good: `"a"`, bad: `"b"`},
	"else":  {schema: `{"if":{"type":"string"},"else":{"const":1}}`, good: `1`, bad: `2`},

	"then alone": {schema: `{"then":{"const":1}}`, bad: `2`, draft07: `"if"`, draft2020: `"if"`},
	"else alone": {schema: `{"else":{"const":1}}`, bad: `2`, draft07: `"if"`, draft2020: `"if"`},

	"format":           {schema: `{"format":"ipv4"}`, bad: `"x"`, draft07: `"format"`, draft2020: `"format"`},
	"contentEncoding":  {schema: `{"contentEncoding":"base64"}`, bad: `"%"`, draft07: `"pattern"`, draft2020: `"pattern"`},
	"contentMediaType": {schema: `{"contentMediaType":"application/json"}`, bad: `"{"`, draft07: `"pattern"`, draft2020: `"pattern"`},
	"contentSchema":    {schema: `{"contentSchema":{"const":1}}`, bad: `"2"`, draft07: `"contentSchema"`, draft2020: `"contentSchema"`},
	"unknown":          {schema: `{"allowedValues":["a"]}`, bad: `"b"`, draft07: `"allowedValues"`, draft2020: `"allowedValues"`},
}

// These restrict nothing in either dialect.
var annotations = []string{"$id", "$schema", "$comment", "title", "description", "default", "deprecated", "readOnly",
	"writeOnly", "examples"}

// Each keyword is enforced or refused in both dialects, never ignored.
func TestEveryKeywordIsEnforcedOrRefused(t *testing.T) {
	for _, field := range reflect.VisibleFields(reflect.TypeFor[jsonschema.Schema]()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if _, ok := keywordCases[name]; !ok && name != "-" && !slices.Contains(annotations, name) {
			t.Errorf("the schema library knows %q; add it to keywordCases or annotations", name)
		}
		// These fields have no JSON name of their own; "type", "items" and
		// "dependencies" have cases above.
		if name == "-" && !slices.Contains([]string{"DependencySchemas", "DependencyStrings", "Type", "Types", "Items",
			"ItemsArray", "Extra", "PropertyOrder"}, field.Name) {
			t.Errorf("the schema library has a new field %q; check which keyword fills it", field.Name)
		}
	}
	for name, tc := range keywordCases {
		// The root's "$schema" decides, whatever the restriction itself declares.
		for _, nested := range []string{"", draft07Dialect, draft2020} {
			schema := tc.schema
			if nested != "" {
				schema = `{"$schema":"` + nested + `",` + schema[1:]
			}
			checkKeyword(t, name+", draft-07", `"$schema":"`+draft07Dialect+`",`, schema, "draft-07", tc.draft07, tc)
			checkKeyword(t, name+", draft 2020-12", `"$schema":"`+draft2020+`",`, schema, "draft 2020-12", tc.draft2020, tc)
			checkKeyword(t, name+", no dialect", ``, schema, "draft 2020-12", tc.draft2020, tc)
		}
	}
}

// A blank keyword, such as "enum:" in YAML, is refused and not taken as absent.
func TestKeywordsWithoutAValueAreRefused(t *testing.T) {
	keywords := []string{"type", "items", "dependencies", "allowedValues"}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[jsonschema.Schema]()) {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "-" && name != "const" && !slices.Contains(annotations, name) {
			keywords = append(keywords, name)
		}
	}
	positions := []string{`%s`, `{"properties":{"enum":%s}}`, `{"patternProperties":{"^a":%s}}`, `{"$defs":{"type":%s}}`,
		`{"definitions":{"a":%s}}`, `{"dependentSchemas":{"a":%s}}`, `{"dependencies":{"a":%s}}`, `{"items":%s}`,
		`{"items":[true,%s]}`, `{"prefixItems":[%s]}`, `{"additionalItems":%s}`, `{"unevaluatedItems":%s}`, `{"contains":%s}`,
		`{"additionalProperties":%s}`, `{"unevaluatedProperties":%s}`, `{"propertyNames":%s}`, `{"allOf":[%s]}`,
		`{"anyOf":[true,%s]}`, `{"oneOf":[%s]}`, `{"not":%s}`, `{"if":%s}`, `{"then":%s}`, `{"else":%s}`,
		`{"contentSchema":%s}`, `{"properties":{"a":{"items":{"anyOf":[%s]}}}}`}
	for _, root := range []string{``, `"$schema":"` + draft07Dialect + `",`, `"$schema":"` + draft2020 + `",`} {
		compile := func(schema string) error {
			_, err := mcppolicy.Compile([]byte(`{` + root + schema[1:]))
			return err
		}
		for _, keyword := range keywords {
			for _, position := range positions {
				schema := strings.Replace(position, "%s", `{"`+keyword+`":null}`, 1)
				if err := compile(schema); err == nil || !strings.Contains(err.Error(), `"`+keyword+`" has no value;`) {
					t.Errorf("{%s%s: got %v", root, schema[1:], err)
				}
			}
		}
		for _, keyword := range []string{"$ref", "$dynamicRef", "type", "pattern", "format", "contentEncoding", "contentMediaType"} {
			if err := compile(`{"` + keyword + `":""}`); err == nil || !strings.Contains(err.Error(), `"`+keyword+`" has no value;`) {
				t.Errorf("{%s an empty %s: got %v", root, keyword, err)
			}
		}
		for _, position := range positions[1:] {
			err := compile(strings.Replace(position, "%s", "null", 1))
			if err == nil || !strings.Contains(err.Error(), "no value") {
				t.Errorf("{%s null schema in %s: got %v", root, position, err)
			}
		}
		if err := compile(`{"dependentRequired":{"a":null}}`); err == nil || !strings.Contains(err.Error(), `no value for "a"`) {
			t.Errorf("{%s null list of names: got %v", root, err)
		}
	}
}

// Null is a value for const and inside the user's own data, and the names a
// user chooses are not keywords.
func TestNullInUserValuesIsKept(t *testing.T) {
	for _, dialect := range []string{"", draft07Dialect, draft2020} {
		for _, tc := range []keywordCase{
			{schema: `{"const":null}`, good: `null`, bad: `1`},
			{schema: `{"const":""}`, good: `""`, bad: `"a"`},
			{schema: `{"const":{"enum":null,"not":[null]}}`, good: `{"enum":null,"not":[null]}`, bad: `{}`},
			{schema: `{"enum":["a",null,{"type":null,"pattern":""}]}`, good: `null`, bad: `"b"`},
			{schema: `{"const":1,"default":null,"examples":[null,{"enum":null}],"title":null,"description":""}`, good: `1`, bad: `2`},
			{schema: `{"const":1,"default":{"enum":null,"$ref":""}}`, good: `1`, bad: `2`},
			{schema: `{"required":["enum"],"properties":{"enum":{"const":null},"$ref":{"const":1}}}`, good: `{"enum":null}`, bad: `{"enum":1}`},
		} {
			root := ""
			if dialect != "" {
				root = `"$schema":"` + dialect + `",`
			}
			checkKeyword(t, "null in user values", root, tc.schema, "", "", tc)
		}
	}
}

func checkKeyword(t *testing.T, name, root, schema, dialect, refusal string, tc keywordCase) {
	t.Helper()
	definitions := `"$defs"`
	if strings.Contains(schema, "#/definitions/") {
		definitions = `"definitions"`
	}
	constraint, err := mcppolicy.Compile([]byte(`{` + root + `"properties":{"v":` + schema + `},` + definitions + `:{"one":{"const":1}}}`))
	if err != nil {
		switch {
		case refusal == "":
			t.Errorf("%s: refused a keyword that works: %v", name, err)
		case refusal != refused && !strings.Contains(err.Error(), refusal):
			t.Errorf("%s: %q does not name %s", name, err, refusal)
		case strings.Contains(err.Error(), "has no effect") && !strings.Contains(err.Error(), "in "+dialect):
			t.Errorf("%s: %q does not name the dialect", name, err)
		}
		return
	}
	accepts := func(value string) bool {
		arguments, err := mcppolicy.DecodeObject([]byte(`{"v":` + value + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return constraint.Validate(arguments) == nil
	}
	if accepts(tc.bad) {
		t.Errorf("%s: silently ignored: %s accepts %s", name, schema, tc.bad)
	} else if refusal != "" {
		t.Errorf("%s: enforced, but the table expects a refusal", name)
	}
	if tc.good != "" && !accepts(tc.good) {
		t.Errorf("%s: %s refuses %s", name, schema, tc.good)
	}
}

// What an ignored keyword would not restrict is no reason to refuse a policy.
func TestKeywordsThatRestrictNothingAreAccepted(t *testing.T) {
	for _, dialect := range []string{"", draft07Dialect, draft2020} {
		root := `{`
		if dialect != "" {
			root = `{"$schema":"` + dialect + `",`
		}
		for _, schema := range []string{
			`"$id":"urn:policy","$comment":"c","title":"t","description":"d","default":{},"examples":[{}],"deprecated":true,"readOnly":true,"writeOnly":true}`,
			`"dependencies":{},"dependentRequired":{},"dependentSchemas":{}}`,
			`"properties":{"v":{"items":[],"prefixItems":[],"additionalItems":true}}}`,
			`"properties":{"v":{"minContains":0,"then":true,"else":{},"if":{"const":1}}}}`,
			`"properties":{"dependencies":{"const":1},"prefixItems":{"const":1},"dependentRequired":{"const":1}}}`,
			`"properties":{"v":{"enum":[{"dependencies":{"a":["b"]},"prefixItems":[1],"additionalItems":false}]}}}`,
		} {
			if _, err := mcppolicy.Compile([]byte(root + schema)); err != nil {
				t.Errorf("refused %s%s: %v", root, schema, err)
			}
		}
	}
}
