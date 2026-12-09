package strictjson

import (
	"encoding/json"
	"reflect"
	"testing"
)

type document struct {
	Name  string         `json:"name"`
	Items []item         `json:"items"`
	Extra map[string]int `json:"extra"`
}

type item struct {
	Size int `json:"size"`
}

func TestDecodeRefusesEveryDocumentWithMoreThanOneReading(t *testing.T) {
	for name, data := range map[string]string{
		"repeated key":       `{"name":"a","name":"b"}`,
		"case variant":       `{"name":"a","Name":"b"}`,
		"folded variant":     `{"items":[{"size":1,"ſize":2}]}`, // U+017F LONG S folds to s
		"map key case":       `{"extra":{"k":1,"K":2}}`,
		"kelvin sign folded": `{"extra":{"k":1,"K":2}}`, // U+212A KELVIN SIGN folds to k
		"repeated in array":  `{"items":[{"size":1},{"size":1,"size":2}]}`,
		"too deep":           `{"items":[{"size":[[1]]}]}`,
		"trailing value":     `{"name":"a"} {}`,
		"unknown field":      `{"nickname":"a"}`,
		"not JSON":           `{"name":`,
	} {
		var target document
		if err := Decode([]byte(data), 3, &target); err == nil {
			t.Errorf("%s: %s decoded to %+v", name, data, target)
		}
	}
}

func TestDecodeAcceptsADocumentWithOneReading(t *testing.T) {
	var target document
	data := `{"name":"a","items":[{"size":1},{"size":2}],"extra":{"k":1,"j":2}}`
	if err := Decode([]byte(data), 3, &target); err != nil || target.Name != "a" || len(target.Items) != 2 || target.Extra["j"] != 2 {
		t.Fatalf("err=%v target=%+v", err, target)
	}
}

// fold must agree with encoding/json's field matching in both directions.
func TestFoldMatchesKeysExactlyWhenEncodingJSONDoes(t *testing.T) {
	for _, pair := range [][2]string{{"size", "SIZE"}, {"size", "ſize"}, {"k", "K"}, {"id", "İd"}, {"size", "sise"}} {
		matches := matchesField(pair[0], pair[1])
		if folded := fold(pair[0]) == fold(pair[1]); folded != matches {
			t.Errorf("%q and %q: fold equal %v, encoding/json matches %v", pair[0], pair[1], folded, matches)
		}
	}
}

// matchesField reports whether encoding/json decodes key into a struct field
// named field.
func matchesField(field, key string) bool {
	typ := reflect.StructOf([]reflect.StructField{{Name: "F", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:"` + field + `"`)}})
	value := reflect.New(typ)
	data, _ := json.Marshal(map[string]int{key: 1})
	_ = json.Unmarshal(data, value.Interface())
	return value.Elem().Field(0).Int() == 1
}
