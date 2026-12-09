package main

import (
	"errors"
	"reflect"
	"testing"
)

// markedStore is a Copilot store whose writer stopped after its marker: no
// whole login, and not empty.
const markedStore = "#/ Copilot settings\n{\"loggedInUsers\":[{\"login\":\"octocat\"}]}\n"

// copilotStartingAgainst is a Copilot session's login sync started against a
// store holding stored, after the supervisor's own start-up write: the
// workspace trust it merges into config.json before launch.
func copilotStartingAgainst(t *testing.T, stored string) *loginSync {
	t.Helper()
	return copilotLaunched(t, copilotStore(t, stored))
}

// A Copilot session that starts while the store holds no whole login starts
// signed out, and the supervisor then writes workspace trust into its
// config.json. That config is not a change the harness made, so it never
// replaces the store, which every other session would copy in and lose its
// login. A sign-in the harness then makes does replace it.
func TestStartingAgainstAnUnfinishedStoreLeavesItForASignIn(t *testing.T) {
	l := copilotStartingAgainst(t, markedStore)
	for range 2 {
		if err := l.sync(); !errors.Is(err, errStoreNotWhole) {
			t.Fatalf("a sync of the unfinished store: %v", err)
		}
	}
	if got := content(t, l.stored); got != markedStore {
		t.Fatalf("the supervisor's own start-up write replaced the store: %q", got)
	}
	rewrite(t, l, signedInAs("hubot", "gho_hubot")) // The harness signs in.
	syncAll(t, l)
	if got := decoded(t, l.stored)["loggedInUsers"]; !reflect.DeepEqual(got,
		[]any{map[string]any{"host": "https://github.com", "login": "hubot"}}) {
		t.Fatalf("a sign-in did not repair the store: %q", content(t, l.stored))
	}
}

// With a whole store the session starts from its login, and the trust the
// supervisor merges stays in the session: the store keeps the sign-in alone.
func TestStartingAgainstAWholeStoreKeepsTheTrustInTheSession(t *testing.T) {
	l := copilotStartingAgainst(t, copilotSignedIn)
	syncAll(t, l)
	if config := decoded(t, l.native); config["loggedInUsers"] == nil || config["trustedFolders"] == nil {
		t.Fatalf("the session holds %v", config)
	}
	if got := content(t, l.stored); got != copilotSignedIn {
		t.Fatalf("the supervisor's trust reached the store: %q", got)
	}
}
