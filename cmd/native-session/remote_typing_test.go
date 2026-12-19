package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"golang.org/x/term"
)

const fakeClaudeEnv = "SPROOZI_FAKE_CLAUDE"

// How the fake client departs from a prompt that offers the command.
const (
	fakePrompt = "prompt"
	// fakeText prints the menu's words without a menu.
	fakeText = "text"
	// fakeDialog opens a dialog as soon as the menu shows.
	fakeDialog = "dialog"
	// fakeLate lists the remote-control command only once it looked again.
	fakeLate = "late"
)

// fakeClaude draws what Claude Code 2.1.348 does, as the stock-client test
// recorded it: Ctrl-S puts a draft aside or brings it back, and a moment after
// a submission a text draft replaces whatever the prompt holds.
func fakeClaude(mode string) {
	if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
		panic(err)
	}
	draft, stash, menu, dialog, late := "", "", false, false, mode == fakeLate
	prompt := func() { fmt.Printf("PROMPT<%s>", draft) }
	keys := make(chan string)
	go func() {
		defer close(keys)
		buffer := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buffer)
			if err != nil {
				return
			}
			keys <- string(buffer[:n])
		}
	}()
	var restore <-chan time.Time
	prompt()
	for {
		select {
		case <-restore:
			switch {
			case stash == "":
			case strings.HasPrefix(stash, "!"):
				fmt.Print("draft stashed")
			default:
				draft, stash = stash, ""
				fmt.Print("draft restored")
			}
			prompt()
		case typed, open := <-keys:
			if !open {
				return
			}
			for typed != "" {
				key := typed[:1]
				if rest, pasted := strings.CutPrefix(typed, "\x1b[200~"); pasted {
					key, typed, _ = strings.Cut(rest, "\x1b[201~")
					draft += key
				} else {
					typed = typed[1:]
				}
				switch {
				case key == "\r" && dialog:
					fmt.Print("ANSWERED")
				case key == "\r":
					fmt.Printf("SUBMITTED<%s>", draft)
					if draft == claudeReloadCommand {
						late = false
						fmt.Print("Reloaded skills: 18 skills available")
					}
					draft, menu = "", false
					restore = time.After(400 * time.Millisecond)
				case key == keyStash && (draft != "" || stash != ""):
					draft, stash = stash, draft
					prompt()
				case key == keyBackspace && draft != "":
					draft, menu = draft[:len(draft)-1], false
				case len(key) == 1 && key >= " " && key != keyBackspace:
					draft += key
				}
				if menu || fakeOtherMenu(draft, late) {
					continue
				}
				menu = true
				if mode == fakeText {
					fmt.Print("The /remote-control page says: Control this session from your phone")
					continue
				}
				if mode == fakeDialog {
					dialog = true
					writeFakeStatus(os.Getpid(), claudeStatusWaiting)
				}
				fmt.Printf("❯ %s     Control this session from your phone\r\n❯ %s", claudeRemoteCommand, claudeRemoteCommand)
			}
		}
	}
}

// fakeOtherMenu draws the menu for draft, unless that is an offered
// remote-control command.
func fakeOtherMenu(draft string, late bool) bool {
	switch {
	case draft == claudeReloadCommand:
		fmt.Printf("❯ %s     Pick up skills added or changed on disk\r\n❯ %s", draft, draft)
	case draft == claudeRemoteCommand && late:
		fmt.Printf("No commands match %q\r\n❯ %s", draft, draft)
	case draft == claudeRemoteCommand:
		return false
	}
	return true
}

func writeFakeStatus(pid int, status string) {
	file := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions", strconv.Itoa(pid)+".json")
	if err := os.WriteFile(file, []byte(`{"status":"`+status+`"}`), 0o600); err != nil {
		panic(err)
	}
}

func TestFakeClaudeProcess(t *testing.T) {
	mode := os.Getenv(fakeClaudeEnv)
	if mode == "" {
		t.Skip("run by startFakeClaude")
	}
	fakeClaude(mode)
}

// startFakeClaude runs fakeClaude in a terminal. press types as a person
// does, whose client repeats keys that the supervisor holds back, and shown is
// what it has printed.
func startFakeClaude(t *testing.T, mode string) (n *nativepty.Supervisor, press func(string), shown func() string) {
	t.Helper()
	before := claudeHome
	claudeHome = testutil.PrivateDir(t)
	if err := os.Mkdir(filepath.Join(claudeHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := nativepty.Start(nativepty.Launch{Executable: os.Args[0], Args: []string{"-test.run=^TestFakeClaudeProcess$"},
		Dir: claudeHome, Env: []string{fakeClaudeEnv + "=" + mode, "CLAUDE_CONFIG_DIR=" + claudeHome,
			"PATH=" + os.Getenv("PATH")},
		Size: nativepty.Size{Rows: 45, Columns: 150}})
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := n.Attach(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = n.Stop(t.Context())
		_ = terminal.Close()
		claudeHome = before
	})
	shown = func() string { return string(n.Tail(64 << 10)) }
	if !testutil.Eventually(30*time.Second, func() bool { return strings.Contains(shown(), "PROMPT<>") }) {
		t.Fatal("the fake client didn't start")
	}
	return n, func(keys string) {
		if !testutil.Eventually(30*time.Second, func() bool {
			_, err := terminal.Write([]byte(keys))
			return err == nil
		}) {
			t.Error("the keys were never taken")
		}
	}, shown
}

// What a person types as soon as they can lands after their draft, and a
// half-typed command comes back too.
func TestConnectingKeepsTheDraftAndTheNextKeys(t *testing.T) {
	for _, draft := range []string{"", "half a prompt", "!half a command"} {
		t.Run(draft, func(t *testing.T) {
			n, press, shown := startFakeClaude(t, fakePrompt)
			if draft != "" {
				press(draft)
			}
			if err := n.Compose(func(typist *nativepty.Typist) error { return claudeConnect(t.Context(), typist) }); err != nil {
				t.Fatalf("%v: %q", err, shown())
			}
			press(" and more")
			press("\r")
			if want := "SUBMITTED<" + draft + " and more>"; !testutil.Eventually(5*time.Second, func() bool {
				return strings.Contains(shown(), want)
			}) {
				t.Errorf("want %s: %q", want, shown())
			}
			if !strings.Contains(shown(), "SUBMITTED<"+claudeRemoteCommand+">") {
				t.Errorf("the command was not submitted: %q", shown())
			}
		})
	}
}

// A client that learnt too late who is signed in has no remote-control
// command. It is made to look again, and the draft survives that too.
func TestConnectingMakesTheClientLookAgain(t *testing.T) {
	for _, draft := range []string{"", "half a prompt"} {
		t.Run(draft, func(t *testing.T) {
			n, press, shown := startFakeClaude(t, fakeLate)
			if draft != "" {
				press(draft)
			}
			connect := func() error {
				return n.Compose(func(typist *nativepty.Typist) error { return claudeConnect(t.Context(), typist) })
			}
			if err := connect(); !errors.Is(err, errNotOffered) {
				t.Fatalf("%v: %q", err, shown())
			}
			if err := connect(); err != nil {
				t.Fatalf("the second try: %v: %q", err, shown())
			}
			press(" and more\r")
			for _, want := range []string{"SUBMITTED<" + claudeReloadCommand + ">", "SUBMITTED<" + claudeRemoteCommand + ">",
				"SUBMITTED<" + draft + " and more>"} {
				if !testutil.Eventually(5*time.Second, func() bool { return strings.Contains(shown(), want) }) {
					t.Errorf("want %s: %q", want, shown())
				}
			}
		})
	}
}

// Enter is pressed only where the client's menu offers the command and no
// dialog has opened meanwhile.
func TestConnectingAnswersNothingElse(t *testing.T) {
	before := remoteKeyWait
	remoteKeyWait = time.Second
	t.Cleanup(func() { remoteKeyWait = before })
	for _, mode := range []string{fakeText, fakeDialog} {
		t.Run(mode, func(t *testing.T) {
			n, _, shown := startFakeClaude(t, mode)
			err := n.Compose(func(typist *nativepty.Typist) error { return claudeConnect(t.Context(), typist) })
			if err == nil {
				t.Error("reported as typed")
			}
			if testutil.Eventually(500*time.Millisecond, func() bool {
				return strings.Contains(shown(), "ANSWERED") || strings.Contains(shown(), "SUBMITTED")
			}) {
				t.Errorf("Enter was pressed: %q", shown())
			}
		})
	}
}

// The agent can replace its status record and sign-in file. Neither may hold
// the supervisor up or lead it to another file.
func TestAgentFilesAreReadWithoutFollowingOrBlocking(t *testing.T) {
	dir := testutil.PrivateDir(t)
	sessions := filepath.Join(dir, "sessions")
	if err := os.Mkdir(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	record := []byte(`{"status":"waiting"}`)
	path := func(pid int) string { return filepath.Join(sessions, strconv.Itoa(pid)+".json") }
	if err := os.WriteFile(path(1), record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path(1), path(2)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path(3), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path(4), append(record, make([]byte, claudeStatusMaxBytes)...), 0o600); err != nil {
		t.Fatal(err)
	}
	for pid, readable := range map[int]bool{1: true, 2: false, 3: false, 4: false} {
		read := make(chan error, 1)
		go func() {
			_, err := claudeStatusOf(dir, pid)
			read <- err
		}()
		select {
		case err := <-read:
			if (err == nil) != readable {
				t.Errorf("record %d: %v", pid, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("record %d held the supervisor up", pid)
		}
	}
}
