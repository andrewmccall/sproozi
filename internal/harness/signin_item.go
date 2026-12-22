package harness

import (
	"encoding/json"
	"regexp"
)

// SignInItem is what a harness's login store holds beside the login file, for
// every session of the login (ADR 0049). The rest of the
// harness's home stays in its session.
//
// An item with a File is the account's record: the supervisor keeps Member of
// that file and the store's copy the same while the harness runs. The record
// goes with the login it was learned with. An item without a File is a private
// directory in the store, which only the harness's own adapter uses.
type SignInItem struct {
	// Store is the item's name in the login store.
	Store string
	// File is the harness's own file, relative to NativeDirectory, and Member
	// its one top-level JSON member that is the record.
	File, Member string
	// Clean returns the part of a record that may pass to another session, in
	// one fixed form, or nil for one that may not. It runs in both
	// directions, because any session of the login can write the store.
	Clean func(value []byte) []byte
}

// What may pass of an account record. A text with spaces could carry words to
// another session's agent, so it stays behind; the client reads it again.
var (
	accountMember = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	accountText   = regexp.MustCompile(`^[A-Za-z0-9_.:+@-]{1,254}$`)
	accountID     = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// maxAccountMembers bounds an account record; Claude Code 2.1.348 writes 17.
const maxAccountMembers = 64

// cleanClaudeAccount passes the flat members of Claude Code's oauthAccount.
// Without this record Claude Code asks for the account's profile when it
// starts, and until that answers it offers no remote control. The time of the
// last profile stays behind, so each session still asks for its own.
func cleanClaudeAccount(value []byte) []byte {
	var record map[string]any
	if json.Unmarshal(value, &record) != nil || len(record) > maxAccountMembers {
		return nil
	}
	kept := map[string]any{}
	for name, member := range record {
		if !accountMember.MatchString(name) || name == "profileFetchedAt" {
			continue
		}
		switch member := member.(type) {
		case nil, bool, float64:
			kept[name] = member
		case string:
			if accountText.MatchString(member) {
				kept[name] = member
			}
		}
	}
	if id, _ := kept["accountUuid"].(string); !accountID.MatchString(id) {
		return nil
	}
	clean, err := json.Marshal(kept)
	if err != nil {
		return nil
	}
	return clean
}
