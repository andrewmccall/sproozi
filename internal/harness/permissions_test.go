package harness

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestPermissionsAllowOrDenyByName(t *testing.T) {
	for text, want := range map[string][]Permission{
		`null`: {PermissionAccount}, `{}`: {PermissionAccount},
		`{"account":"allow"}`: {PermissionAccount}, `{"account":"deny"}`: nil,
	} {
		var p Permissions
		if err := json.Unmarshal([]byte(text), &p); err != nil || !slices.Equal(p.Allowed(), want) {
			t.Errorf("%s allows %q, %v", text, p.Allowed(), err)
		}
	}
	for text, want := range map[string]string{
		`{"acount":"deny"}`: `"acount"`, `{"account":"no"}`: `permissions.account must be "allow" or "deny", not "no"`,
		`{"account":""}`: "permissions.account", `{"account":false}`: "permissions must be", `["account"]`: "permissions must be",
		`"deny"`: "permissions must be",
	} {
		var p Permissions
		if err := json.Unmarshal([]byte(text), &p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", text, err, want)
		}
	}
}
