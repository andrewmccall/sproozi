package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Permission is something that an administrator can allow or deny an agent
// that uses a person's own sign-in (ADR 0098).
type Permission string

// PermissionAccount lets the agent read the files, plan usage and settings of
// the person's account. It covers no connector, no other session, and nothing
// that sends or changes something.
const PermissionAccount Permission = "account"

// permissionDefaults are the permissions there are, and whether each is
// allowed when the configuration omits it.
var permissionDefaults = map[Permission]bool{PermissionAccount: true}

// Permissions is the "permissions" setting: "allow" or "deny" by name.
type Permissions map[Permission]bool

// UnmarshalJSON refuses a name or a word that it doesn't know, so that a
// misspelled denial can't pass for one.
func (p *Permissions) UnmarshalJSON(data []byte) error {
	var words map[Permission]string
	if err := json.Unmarshal(data, &words); err != nil {
		return errors.New(`permissions must be an object of names with "allow" or "deny"`)
	}
	*p = make(Permissions, len(words))
	for name, word := range words {
		if _, known := permissionDefaults[name]; !known {
			return fmt.Errorf(`permissions has %q, which is none; there is %q`, string(name), string(PermissionAccount))
		}
		if word != "allow" && word != "deny" {
			return fmt.Errorf(`permissions.%s must be "allow" or "deny", not %q`, name, word)
		}
		(*p)[name] = word == "allow"
	}
	return nil
}

// Allowed lists the permissions that p allows, with the default for each that
// it omits.
func (p Permissions) Allowed() []Permission {
	var allowed []Permission
	for name, standard := range permissionDefaults {
		if set, ok := p[name]; ok && set || !ok && standard {
			allowed = append(allowed, name)
		}
	}
	slices.Sort(allowed)
	return allowed
}
