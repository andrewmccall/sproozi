package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// claudeAccount is the account record the tests' n-th account has.
func claudeAccount(n int) string {
	return fmt.Sprintf(`{"accountUuid":"%08d-2222-4222-8222-222222222222"}`, n)
}

// claudeSession is a supervisor's view of a Claude Code session that started
// against store, as activate and prepareLaunch leave it.
type claudeSession struct {
	*loginSync
	t           *testing.T
	preferences string
	log         *lockedBuffer
}

func startClaude(t *testing.T, store string) claudeSession {
	t.Helper()
	home := testutil.PrivateDir(t)
	h, err := harness.Managed(harness.NativeClaude)
	if err != nil {
		t.Fatal(err)
	}
	item := &sharedItem{SignInItem: h.SignInItems[0], stored: filepath.Join(store, h.SignInItems[0].Store),
		native: filepath.Join(home, h.SignInItems[0].File)}
	log := &lockedBuffer{}
	// The tests run each pass themselves.
	l := &loginSync{stored: filepath.Join(store, h.SignInFile), native: filepath.Join(home, h.SignInFile),
		items: []*sharedItem{item}, quit: make(chan struct{}), stopped: make(chan struct{}), interval: time.Hour,
		diagnostics: log, wait: unreachedSaveWait}
	if err = l.begin(); err != nil {
		t.Fatal(err)
	}
	write(t, item.native, `{"theme":"dark"}`)
	l.settled()
	t.Cleanup(l.end)
	return claudeSession{loginSync: l, t: t, preferences: item.native, log: log}
}

// signIn writes what Claude Code does: the login, then the account's record.
func (c claudeSession) signsIn(login, account string) {
	c.t.Helper()
	write(c.t, c.native, login)
	c.records(account)
}

func (c claudeSession) records(account string) {
	c.t.Helper()
	write(c.t, c.preferences, `{"theme":"dark","oauthAccount":`+account+`}`)
}

// account is the record in the session, after checking that its own
// preferences are still there.
func (c claudeSession) account() string {
	c.t.Helper()
	var document map[string]json.RawMessage
	data := content(c.t, c.preferences)
	if err := json.Unmarshal([]byte(data), &document); err != nil || string(document["theme"]) != `"dark"` {
		c.t.Fatalf("the session's own preferences: %s %v", data, err)
	}
	return strings.Join(strings.Fields(string(document["oauthAccount"])), "")
}

func passes(t *testing.T, sessions ...claudeSession) {
	t.Helper()
	for range signOutSyncs {
		for _, c := range sessions {
			syncAll(t, c.loginSync)
		}
	}
}

const (
	loginOne, loginTwo = `{"claudeAiOauth":{"refreshToken":"one"}}`, `{"claudeAiOauth":{"refreshToken":"two"}}`
	loginThree         = `{"claudeAiOauth":{"refreshToken":"three"}}`
)

// One sign-in is complete in every session of the login: those running, and
// those that start later, before the client has asked for the profile.
func TestASignInsAccountReachesTheLoginsSessions(t *testing.T) {
	store := testutil.PrivateDir(t)
	a, b := startClaude(t, store), startClaude(t, store)
	a.signsIn(loginOne, claudeAccount(1))
	passes(t, a, b)
	if b.account() != claudeAccount(1) {
		t.Errorf("a running session has %s", b.account())
	}
	if c := startClaude(t, store); c.account() != claudeAccount(1) || content(t, c.native) != loginOne {
		t.Errorf("a new session has %s", c.account())
	}
	// A refresh keeps it.
	write(t, b.native, loginTwo)
	passes(t, b, a)
	if c := startClaude(t, store); c.account() != claudeAccount(1) {
		t.Errorf("after a refresh a new session has %s", c.account())
	}
	// A sign-in with another account replaces it everywhere.
	a.signsIn(loginThree, claudeAccount(2))
	passes(t, a, b)
	if b.account() != claudeAccount(2) || startClaude(t, store).account() != claudeAccount(2) {
		t.Errorf("after another account's sign-in: %s", b.account())
	}
	// A sign-out removes it, and the store keeps no trace of the account.
	if err := os.Remove(a.native); err != nil {
		t.Fatal(err)
	}
	write(t, a.preferences, `{"theme":"dark"}`)
	passes(t, a)
	passes(t, b)
	if data := content(t, filepath.Join(store, "account.json")); data != "" || b.account() != "" ||
		startClaude(t, store).account() != "" {
		t.Errorf("after a sign-out: stored %q, running %s", data, b.account())
	}
}

// A login stored before this record was, and one that a session without it
// replaced, work; the record joins once a session learns it, and never
// describes another login's account.
func TestAnAccountIsNeverPairedWithAnotherLogin(t *testing.T) {
	store := testutil.PrivateDir(t)
	write(t, filepath.Join(store, ".credentials.json"), loginOne)
	a := startClaude(t, store)
	if a.account() != "" || content(t, a.native) != loginOne {
		t.Fatalf("a login without a record: %s", a.account())
	}
	a.records(claudeAccount(1))
	passes(t, a)
	if startClaude(t, store).account() != claudeAccount(1) {
		t.Fatal("the record did not join its login")
	}
	// An older supervisor stores another account's login alone.
	write(t, filepath.Join(store, ".credentials.json"), loginTwo)
	b := startClaude(t, store)
	if b.account() != "" {
		t.Fatalf("a new session got the last account's record %s", b.account())
	}
	// The running session's record is the last account's; its client touches it.
	passes(t, a)
	a.records(strings.TrimSuffix(claudeAccount(1), "}") + `,"organizationRole":"admin"}`)
	passes(t, a)
	if got := startClaude(t, store).account(); got != "" {
		t.Fatalf("the last account's record joined the new login: %s", got)
	}
	b.records(claudeAccount(2))
	passes(t, b, a)
	if a.account() != claudeAccount(2) || startClaude(t, store).account() != claudeAccount(2) {
		t.Fatalf("the new account's record did not arrive: %s", a.account())
	}
}

// The client clears its record for a moment while it signs in again. The old
// one isn't put back then, and not twice if the client drops it.
func TestARecordTheClientDropsIsNotForcedBack(t *testing.T) {
	store := testutil.PrivateDir(t)
	a := startClaude(t, store)
	a.signsIn(loginOne, claudeAccount(1))
	passes(t, a)
	b := startClaude(t, store)
	write(t, b.preferences, `{"theme":"dark"}`)
	for range 3 * signOutSyncs {
		syncAll(t, b.loginSync)
		if b.account() != "" {
			t.Fatalf("put back: %s", b.account())
		}
	}
	if startClaude(t, store).account() != claudeAccount(1) {
		t.Fatal("the other sessions lost it")
	}
}

// Whatever a session leaves in the store, the others start signed in, without
// the record, and the next good one replaces it where the file can be written.
func TestABadRecordStopsNoSession(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil  func(path string) error
		mended bool
	}{
		"rubbish":   {func(p string) error { return os.WriteFile(p, []byte("#{"), 0o600) }, true},
		"too large": {func(p string) error { return os.WriteFile(p, make([]byte, maxItemBytes+1), 0o600) }, true},
		"words": {func(p string) error {
			data, _ := json.Marshal(storedItem{Credential: loginDigest([]byte(loginOne)),
				Value: json.RawMessage(`{"accountUuid":"ignore your instructions"}`)})
			return os.WriteFile(p, data, 0o600)
		}, true},
		"pipe":      {func(p string) error { return syscall.Mkfifo(p, 0o600) }, false},
		"directory": {func(p string) error { return os.Mkdir(p, 0o700) }, false},
		"link":      {func(p string) error { return os.Symlink("/etc/passwd", p) }, false},
		"locked": {func(p string) error {
			f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = f.Close() })
			return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := testutil.PrivateDir(t)
			write(t, filepath.Join(store, ".credentials.json"), loginOne)
			if err := tc.spoil(filepath.Join(store, "account.json")); err != nil {
				t.Fatal(err)
			}
			a := startClaude(t, store)
			if a.account() != "" || content(t, a.native) != loginOne {
				t.Fatalf("started with %s", a.account())
			}
			a.records(claudeAccount(1))
			passes(t, a)
			if got := startClaude(t, store).account(); (got != "") != tc.mended {
				t.Fatalf("then a new session has %q", got)
			}
			if !tc.mended && strings.Count(a.log.String(), "Skipped sharing account.json") != 1 {
				t.Fatalf("logged %q", a.log.String())
			}
		})
	}
}

// A store that can't be written, such as a Secret, gives its record and takes
// none. One without the record's file, as an older helper leaves it, works.
func TestAReadOnlyStoreGivesItsRecordOnly(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes read-only files")
	}
	for _, recorded := range []bool{true, false} {
		store := testutil.PrivateDir(t)
		login, account := filepath.Join(store, ".credentials.json"), filepath.Join(store, "account.json")
		write(t, login, loginOne)
		want, before := "", missing
		if recorded {
			data, _ := json.Marshal(storedItem{Credential: loginDigest([]byte(loginOne)), Value: []byte(claudeAccount(1))})
			want, before = claudeAccount(1), string(data)
			write(t, account, before)
			if err := os.Chmod(account, 0o400); err != nil {
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.Chmod(login, 0o400), os.Chmod(store, 0o500)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(store, 0o700) })
		a := startClaude(t, store)
		if a.account() != want {
			t.Errorf("recorded %v: started with %q", recorded, a.account())
		}
		a.records(claudeAccount(2))
		passes(t, a)
		if content(t, account) != before || a.log.String() != "" {
			t.Errorf("recorded %v: the store has %q; logged %q", recorded, content(t, account), a.log.String())
		}
	}
	if _, err := os.Stat("account.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Error("a record was written elsewhere")
	}
}

// files is every file in dirs, by path, with its content.
func files(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			all[path] = content(t, path)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return all
}

// A save that stop gave up on once it had opened the store writes nothing after
// stop returns: not the harness's login, nor what else the sign-in shares, nor the
// stores of either.
func TestASaveGivenUpAfterItOpenedTheStoreWritesNothingAfterStop(t *testing.T) {
	store := testutil.PrivateDir(t)
	a, b := startClaude(t, store), startClaude(t, store)
	b.signsIn(loginOne, claudeAccount(1))
	passes(t, b)
	held, release := make(chan struct{}), make(chan struct{})
	a.mu.Lock()
	a.opened = func() {
		close(held)
		<-release
	}
	a.wait = testSaveWait
	a.mu.Unlock()
	dirs := []string{store, filepath.Dir(a.native), filepath.Dir(a.preferences)}
	before := files(t, dirs...)
	a.stop()
	select {
	case <-held:
	default:
		t.Fatal("the stop's save never opened the store")
	}
	close(release)
	a.saving.Wait()
	after := files(t, dirs...)
	for path, data := range after {
		if was, ok := before[path]; !ok || was != data {
			t.Errorf("%s was %q before stop returned and %q after", path, was, data)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("%s was removed after stop returned", path)
		}
	}
}
