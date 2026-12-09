// Package nativeconfig validates trusted stock-client settings without depending
// on runtime, API, checkpoint or transport packages.
package nativeconfig

import (
	"errors"
	"strings"
	"unicode"
)

// Validate accepts bounded administrator-selected Codex launch settings. Values
// remain native TOML, interpreted by the native client. Keys are read as TOML
// dotted keys, as a user's overrides are, so no spelling of a key can replace
// the separately owned developer instructions, startup update gate or control
// connection. Administrators are trusted with every other key, including
// those a user may not set.
func Validate(model string, options []string) error {
	if len(model) > 128 || strings.ContainsAny(model, "\x00\r\n") || len(options) > 32 {
		return errors.New("invalid managed native model or option count")
	}
	for _, option := range options {
		if len(option) > 4096 || strings.ContainsAny(option, "\x00\r\n") {
			return errors.New("native option must be bounded and single-line")
		}
		key, err := assignmentKey(option)
		if err != nil {
			return err
		}
		// Reserved keys compare as DottedKey reads them, so a quoted, escaped
		// or spaced spelling of one is refused too. A quoted part holding "."
		// is split, as a user's override is compared, whatever the client's
		// parser makes of it.
		key = strings.Split(strings.Join(key, "."), ".")
		switch {
		case key[0] == "developer_instructions", key[0] == "check_for_update_on_startup",
			// The Sproozi control connection follows these options; a whole-table
			// or sibling assignment could still disable or redirect it.
			key[0] == "mcp_servers" && (len(key) == 1 || key[1] == ControlMCPServer):
			return errors.New("native option cannot replace a reserved setting")
		}
	}
	return nil
}

// ControlMCPServer names the Sproozi control connection. The API re-exports it;
// it is defined here because this package cannot import the API.
const ControlMCPServer = "sproozi"

// assignmentKey reads option as a TOML dotted key, "=" and a value, the
// grammar ValidateNativeArgs reads a user's override with. Each part must be
// non-empty and hold no control character.
func assignmentKey(option string) ([]string, error) {
	key, rest, ok := DottedKey(option)
	if !ok || !strings.HasPrefix(rest, "=") {
		return nil, errors.New(`native option must be a TOML key, "=" and a value`)
	}
	if strings.TrimSpace(rest[1:]) == "" {
		return nil, errors.New("native option requires a value")
	}
	for _, part := range key {
		if part == "" || strings.ContainsFunc(part, unicode.IsControl) {
			return nil, errors.New("native option key has an empty part or a control character")
		}
	}
	return key, nil
}
