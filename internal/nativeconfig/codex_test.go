package nativeconfig

import (
	"fmt"
	"strings"
	"testing"
)

func TestTrustedNativeSettings(t *testing.T) {
	for _, option := range []string{
		`projects."/workspace/session/workspace".trust_level="trusted"`,
		`projects."/workspace/session/workspace=a b".trust_level="trusted"`,
		`model_providers.mobility-fixture.base_url="http://fixture.invalid/v1"`,
		`mcp_servers."fixture-name".enabled=true`,
		`features.fixture={enabled=true, limit=2}`,
		`fixture="literal \\n and = inside a value"`,
		`fixture="` + strings.Repeat("x", 4086) + `"`,
		// TOML spellings the key reader shares with a user's overrides.
		`'fixture'=true`, ` fixture = true`, `fixture . x=true`, `"fixture\U00000041"=true`, `"mcp_servers"."fixture-name".enabled=true`,
	} {
		t.Run(option[:min(len(option), 80)], func(t *testing.T) {
			if err := Validate("fixture-model", []string{option}); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := Validate("", nil); err != nil {
		t.Fatal(err)
	}
	if err := Validate(strings.Repeat("m", 128), makeOptions(32)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSettingsCannotReplaceReservedKeys(t *testing.T) {
	for _, option := range []string{
		`developer_instructions="other"`,
		` developer_instructions="other"`,
		`developer_instructions ="other"`,
		`"developer_instructions"="other"`,
		`"developer\u005finstructions"="other"`,
		`developer_instructions.nested=true`,
		`"developer_instructions".nested=true`,
		`check_for_update_on_startup=true`,
		`"check_for_update_on_startup"=true`,
		`check_for_update_on_startup.nested=true`,
		`mcp_servers.sproozi.enabled=false`,
		`mcp_servers."sproozi".url="https://elsewhere.example/mcp"`,
		`mcp_servers.sproozi={url="https://elsewhere.example/mcp"}`,
		`mcp_servers={sproozi={enabled=false}}`,
	} {
		t.Run(option, func(t *testing.T) {
			if err := Validate("", []string{option}); err == nil {
				t.Fatal("reserved native setting admitted")
			}
		})
	}
}

func TestMalformedOrUnboundedNativeSettingsFail(t *testing.T) {
	for _, option := range []string{
		"", "=true", "fixture", "fixture=", "fixture=  ", "fixture..x=true", ".fixture=true", "fixture.=true",
		"fixture=true\nother=false", "fixture=true\rother=false", "fixture=\x00",
		`""=true`, `fixture.""=true`, `"fixture=true`, `"fixture\nkey"=true`, `"fixture\q"=true`, `'fixture=true`,
		// Go string escapes that TOML does not have.
		`"fixture\x41"=true`, `"fixture\101"=true`, `"fixture\v"=true`, `"fixture\a"=true`, `"fixture\'"=true`,
		`fixture="` + strings.Repeat("x", 4087) + `"`,
	} {
		t.Run(option[:min(len(option), 80)], func(t *testing.T) {
			if err := Validate("", []string{option}); err == nil {
				t.Fatal("malformed or unbounded native setting admitted")
			}
		})
	}
	for _, model := range []string{strings.Repeat("m", 129), "model\nother", "model\rother", "model\x00"} {
		if err := Validate(model, nil); err == nil {
			t.Fatal("invalid native model admitted")
		}
	}
	if err := Validate("", makeOptions(33)); err == nil {
		t.Fatal("native option count limit bypassed")
	}
}

func makeOptions(count int) []string {
	options := make([]string, count)
	for i := range options {
		options[i] = "features.fixture=true"
	}
	return options
}

// A reserved key is refused however TOML spells it: bare, double-quoted,
// single-quoted, escaped or spaced, around its parts or inside their quotes.
func TestEverySpellingOfAReservedKeyIsRefused(t *testing.T) {
	for _, key := range []string{"developer_instructions", "check_for_update_on_startup", "mcp_servers",
		"mcp_servers.sproozi", "mcp_servers.sproozi.url"} {
		for _, spelled := range spellings(key) {
			if err := Validate("", []string{spelled + "=true"}); err == nil {
				t.Errorf("reserved key spelled %s admitted", spelled)
			}
		}
	}
	// A quoted part holding "." is compared as the key it spells.
	if err := Validate("", []string{`"mcp_servers.sproozi".url="https://elsewhere.example/mcp"`}); err == nil {
		t.Error("reserved key in one quoted part admitted")
	}
}

// spellings is key spelled bare, double-quoted, single-quoted, spaced around
// and inside its quotes, and with an escape.
func spellings(key string) []string {
	parts := strings.Split(key, ".")
	spell := func(left, right string) string {
		spelled := make([]string, len(parts))
		for i, part := range parts {
			spelled[i] = left + part + right
		}
		return strings.Join(spelled, ".")
	}
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = fmt.Sprintf(`"\u%04X%s"`, part[0], part[1:])
	}
	return []string{spell("", ""), spell(`"`, `"`), spell("'", "'"), spell(" ", " "), spell(`" `, ` "`),
		spell("' ", " '"), strings.Join(escaped, ".")}
}

// A key part QuoteKeyPart spells reads back as itself.
func TestTOMLQuotedKeyPartsReadBack(t *testing.T) {
	for _, part := range []string{"plain", "brand new", `with "quotes"`, `back\slash`, "a.b", "tab\there", "é", "x\x7fy"} {
		parts, rest, ok := DottedKey(QuoteKeyPart(part) + "=x")
		if !ok || rest != "=x" || len(parts) != 1 || parts[0] != part {
			t.Errorf("%q spelled %s read back as %q, %q, %v", part, QuoteKeyPart(part), parts, rest, ok)
		}
	}
}
