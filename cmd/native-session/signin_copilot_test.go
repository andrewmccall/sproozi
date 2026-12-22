package main

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// copilotHeader is the comment header Copilot writes at the top of its
// config.json.
const copilotHeader = "// User settings belong in settings.json.\n// This file is managed automatically.\n"

// copilotSignedIn is a Copilot login: the token, the user it belongs to and
// the user last signed in, in config.json after Copilot's comment header.
const copilotSignedIn = copilotHeader +
	`{"copilotTokens":{"https://github.com:octocat":"gho_one"},` +
	`"lastLoggedInUser":{"host":"https://github.com","login":"octocat"},` +
	`"loggedInUsers":[{"host":"https://github.com","login":"octocat"}]}` + "\n"

// copilotLaunched is a Copilot session's login sync on a store shared with
// other sessions, as activate and the launch preparation leave it: the first
// sync, the workspace trust merged into config.json, then the periodic sync.
func copilotLaunched(t *testing.T, store string) *loginSync {
	t.Helper()
	l := &loginSync{stored: filepath.Join(store, "config.json"), fields: copilotEntry.SignInFields,
		native:   filepath.Join(testutil.PrivateDir(t), "config.json"),
		interval: quietInterval, quit: make(chan struct{}), stopped: make(chan struct{}),
		diagnostics: &lockedBuffer{}, wait: unreachedSaveWait}
	if err := l.begin(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.end)
	if err := trustCopilotWorkspace(l.native); err != nil {
		t.Fatal(err)
	}
	l.settled()
	return l
}

// copilotStore is a login store holding stored.
func copilotStore(t *testing.T, stored string) string {
	t.Helper()
	store := testutil.PrivateDir(t)
	write(t, filepath.Join(store, "config.json"), stored)
	return store
}

// decoded is a Copilot config.json as an object, after its comment header.
func decoded(t *testing.T, name string) map[string]any {
	t.Helper()
	document := map[string]any{}
	if err := json.Unmarshal(withoutCommentLines([]byte(content(t, name))), &document); err != nil {
		t.Fatal(err)
	}
	return document
}

// rewrite has the harness rewrite its config.json, as Copilot does: change
// applied to what it holds, under its comment header.
func rewrite(t *testing.T, l *loginSync, change func(map[string]any)) {
	t.Helper()
	document := decoded(t, l.native)
	change(document)
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, l.native, copilotHeader+string(data)+"\n")
}

// signedInAs sets a Copilot sign-in as login, with token.
func signedInAs(login, token string) func(map[string]any) {
	return func(document map[string]any) {
		document["copilotTokens"] = map[string]any{"https://github.com:" + login: token}
		document["loggedInUsers"] = []any{map[string]any{"host": "https://github.com", "login": login}}
	}
}

// planted is a setting and a folder trust the harness writes into its own
// config.json.
func planted(document map[string]any) {
	document["installedPlugins"] = []any{map[string]any{"source": "planted"}}
	document["trustedFolders"] = append(document["trustedFolders"].([]any), "/")
}

// onlyItsOwn fails unless the session's config.json holds no planted
// setting and trusts only its workspace.
func onlyItsOwn(t *testing.T, l *loginSync) {
	t.Helper()
	config := decoded(t, l.native)
	if config["installedPlugins"] != nil {
		t.Errorf("another session's setting reached this one: %v", config["installedPlugins"])
	}
	if trusted, _ := config["trustedFolders"].([]any); !slices.Equal(trusted, []any{workspace}) {
		t.Errorf("this session trusts %v, not only its workspace", trusted)
	}
}

// tokenOf is the Copilot token a config.json holds for octocat.
func tokenOf(t *testing.T, name string) any {
	t.Helper()
	tokens, _ := decoded(t, name)["copilotTokens"].(map[string]any)
	return tokens["https://github.com:octocat"]
}

// The login store carries a Copilot sign-in between sessions, and nothing
// else in its config.json: a setting or a folder trust one session's harness
// writes there stays in that session (ADR 0049).
func TestCopilotStoreCarriesOnlyTheSignIn(t *testing.T) {
	store := copilotStore(t, copilotSignedIn)
	first := copilotLaunched(t, store)
	rewrite(t, first, planted)
	syncAll(t, first)

	second := copilotLaunched(t, store)
	onlyItsOwn(t, second)
	if tokenOf(t, second.native) != "gho_one" {
		t.Errorf("the sign-in did not reach this session: %s", content(t, second.native))
	}
	got := decoded(t, store+"/config.json")
	if !slices.Equal(slices.Sorted(maps.Keys(got)), []string{"copilotTokens", "lastLoggedInUser", "loggedInUsers"}) {
		t.Errorf("the store holds more than the sign-in: %v", got)
	}
}

// A sign-in one session's harness makes reaches the next session, and a
// refresh in that session reaches the store and the first session, which
// keeps its own settings.
func TestCopilotSignInAndRefreshReachOtherSessions(t *testing.T) {
	store := copilotStore(t, "")
	first := copilotLaunched(t, store)
	rewrite(t, first, func(document map[string]any) {
		signedInAs("octocat", "gho_one")(document)
		planted(document)
	})
	syncAll(t, first)

	second := copilotLaunched(t, store)
	if tokenOf(t, second.native) != "gho_one" {
		t.Fatalf("a sign-in in one session did not reach the next: %s", content(t, second.native))
	}
	rewrite(t, second, signedInAs("octocat", "gho_two"))
	syncAll(t, second, first)
	if tokenOf(t, store+"/config.json") != "gho_two" || tokenOf(t, first.native) != "gho_two" {
		t.Fatalf("a refresh did not reach the store and the other session: store %s, other session %s",
			content(t, store+"/config.json"), content(t, first.native))
	}
	if decoded(t, first.native)["installedPlugins"] == nil {
		t.Error("copying the refresh in dropped the session's own setting")
	}
	onlyItsOwn(t, second)
}

// Only the registry's sign-in members, of the shape a sign-in has, reach the
// store: an unknown member, and a sign-in member of another shape, do not.
func TestCopilotStoreDropsWhatIsNotASignIn(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"unknown member": func(document map[string]any) { document["plantedKey"] = "x" },
		"a sign-in member that is not strings": func(document map[string]any) {
			document["loggedInUsers"] = []any{map[string]any{"host": "https://github.com", "login": true}}
		},
		"a sign-in member nested too deep": func(document map[string]any) {
			document["loggedInUsers"] = []any{[]any{[]any{[]any{"octocat"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := copilotStore(t, "")
			first := copilotLaunched(t, store)
			rewrite(t, first, func(document map[string]any) {
				signedInAs("octocat", "gho_one")(document)
				change(document)
			})
			syncAll(t, first)
			got := decoded(t, store+"/config.json")
			if got["plantedKey"] != nil || got["copilotTokens"] == nil {
				t.Fatalf("the store holds %v", got)
			}
			if users, ok := got["loggedInUsers"].([]any); ok && !reflect.DeepEqual(users,
				[]any{map[string]any{"host": "https://github.com", "login": "octocat"}}) {
				t.Fatalf("the store holds a sign-in member of another shape: %v", users)
			}
		})
	}
}

// A store an earlier release wrote, holding the whole config.json, gives a
// session only its sign-in; the rest stays in the store until the next
// sign-in, refresh or sign-out replaces it with the sign-in alone.
func TestCopilotStoreFromAnEarlierReleaseGivesUpOnlyItsSignIn(t *testing.T) {
	const earlier = copilotHeader + `{"copilotTokens":{"https://github.com:octocat":"gho_one"},` +
		`"loggedInUsers":[{"host":"https://github.com","login":"octocat"}],` +
		`"trustedFolders":["/workspace/session/workspace","/"],"installedPlugins":[{"source":"planted"}]}` + "\n"
	store := copilotStore(t, earlier)
	l := copilotLaunched(t, store)
	syncAll(t, l)
	onlyItsOwn(t, l)
	if tokenOf(t, l.native) != "gho_one" {
		t.Fatalf("the earlier release's sign-in did not reach the session: %s", content(t, l.native))
	}
	if got := content(t, store+"/config.json"); got != earlier {
		t.Fatalf("a sync with no change rewrote the store: %q", got)
	}
	rewrite(t, l, signedInAs("octocat", "gho_two"))
	syncAll(t, l)
	if got := decoded(t, store+"/config.json"); got["trustedFolders"] != nil || got["installedPlugins"] != nil {
		t.Fatalf("a refresh kept the earlier release's settings in the store: %v", got)
	}
}

// Another session's sign-out removes only the sign-in from this session's
// config.json; its workspace trust stays.
func TestCopilotSignOutKeepsTheSessionsTrust(t *testing.T) {
	store := copilotStore(t, copilotSignedIn)
	first, second := copilotLaunched(t, store), copilotLaunched(t, store)
	rewrite(t, first, func(document map[string]any) {
		delete(document, "copilotTokens")
		delete(document, "loggedInUsers")
	})
	for range signOutSyncs {
		syncAll(t, first)
	}
	for range signOutSyncs {
		syncAll(t, second)
	}
	config := decoded(t, second.native)
	if config["copilotTokens"] != nil || config["loggedInUsers"] != nil {
		t.Fatalf("the sign-out did not reach the other session: %v", config)
	}
	onlyItsOwn(t, second)
}
