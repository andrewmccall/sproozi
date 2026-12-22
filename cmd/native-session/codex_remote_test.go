package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/gorilla/websocket"
)

const codexRemoteName = "repository 0a7c5e1e"

func TestCodexLaunchedForRemoteControlRunsAnAppServer(t *testing.T) {
	c := config{Harness: harness.NativeCodex, Instructions: "be brief", Model: "gpt-fixture",
		Options: []string{`a="resume"`},
		Args:    []string{"--enable", "one", "--disable=two", "-cb=3", "--config", "c=4", "--search"}}
	plain := codexArguments(c, "thread")
	if !slices.Contains(plain, "--no-daemon") || slices.Contains(plain, "--remote") {
		t.Fatalf("a launch without remote control changed: %q", plain)
	}
	if server, err := startCodexServer(c, plain, nil, nil); server != nil || err != nil {
		t.Fatalf("a launch without remote control has an app server: %v", err)
	}
	c.RemoteName = codexRemoteName
	terminal := codexArguments(c, "thread")
	for _, refused := range []string{"--no-daemon", "--sandbox", "--ask-for-approval"} {
		if slices.Contains(terminal, refused) {
			t.Errorf("the terminal has %s, which Codex refuses with --remote", refused)
		}
	}
	if terminal[0] != "--remote" || !strings.HasSuffix(strings.Join(terminal, " "), "--search resume thread") {
		t.Errorf("terminal: %q", terminal)
	}
	// Codex refuses the permissions from a terminal that resumes. A new
	// conversation's would otherwise take the app server's, which a phone's has.
	for id, given := range map[string]bool{"": true, "thread": false} {
		args := codexArguments(c, id)
		if slices.Contains(args, `sandbox_mode="danger-full-access"`) != given ||
			slices.Contains(args, `approval_policy="never"`) != given {
			t.Errorf("the terminal's permissions, resuming %q: %q", id, args)
		}
		if !slices.Equal(codexServerArguments(args), codexServerArguments(terminal)) {
			t.Errorf("the app server's arguments depend on what the terminal opens: %q", codexServerArguments(args))
		}
	}
	var settings []string
	server := codexServerArguments(terminal)
	for i, arg := range server {
		if arg == codexConfigFlag {
			settings = append(settings, server[i+1])
		}
	}
	want := []string{`sandbox_mode="danger-full-access"`, `approval_policy="never"`,
		`developer_instructions="be brief"`, "check_for_update_on_startup=false",
		"features.omit_skill_descriptions=false", `a="resume"`, `model="gpt-fixture"`, "features.one=true",
		"features.two=false",
		"b=3", "c=4", "features.respect_system_proxy=true"}
	if !slices.Equal(settings, want) || strings.Join(server[:2], " ") != "app-server --listen" ||
		len(server) != 3+2*len(want) {
		t.Errorf("app server: %q", server)
	}
}

// fakeCodex is an app server on the private socket. Its status is connected
// once it was enabled, or stays at stuck. While it waits after refused
// attempts, its status is waits until it is disabled, whoever enables it.
type fakeCodex struct {
	mu      sync.Mutex
	stuck   string
	waits   string
	code    string
	enabled bool
	codes   int
	methods []string
	clients []any
}

func newFakeCodex(t *testing.T) *fakeCodex {
	t.Helper()
	// A socket's path has a short bound, which the test's own directory can
	// exceed.
	directory, err := os.MkdirTemp("/tmp", "cx")
	if err != nil {
		t.Fatal(err)
	}
	previousSocket, previousHome := socketPath, codexHome
	socketPath, codexHome = filepath.Join(directory, "control.sock"), testutil.PrivateDir(t)
	f := &fakeCodex{}
	listener, err := net.Listen("unix", codexSocket())
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: f, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		socketPath, codexHome = previousSocket, previousHome
		_ = os.RemoveAll(directory)
	})
	return f
}

func (f *fakeCodex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for {
		var q struct {
			ID     *int           `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if conn.ReadJSON(&q) != nil {
			return
		}
		if q.ID == nil {
			continue
		}
		_ = conn.WriteJSON(map[string]any{"method": "remoteControl/status/changed", "params": map[string]any{}})
		_ = conn.WriteJSON(map[string]any{"id": *q.ID, "result": f.answer(q.Method, q.Params)})
	}
}

func (f *fakeCodex) answer(method string, params map[string]any) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methods = append(f.methods, method)
	switch method {
	case "initialize":
		f.clients = append(f.clients, params["clientInfo"].(map[string]any)[stockName])
	case "remoteControl/enable", "remoteControl/disable":
		if params["ephemeral"] != true {
			f.methods = append(f.methods, "kept the switch")
		}
		f.enabled = method == "remoteControl/enable"
		if !f.enabled {
			f.waits = ""
		}
	case "remoteControl/pairing/start":
		f.codes++
		code := f.code
		if code == "" {
			code = fmt.Sprintf("AAAA-%04d", f.codes)
		}
		return map[string]any{"pairingCode": "0410", "manualPairingCode": code, "expiresAt": time.Now().Add(time.Hour).Unix()}
	case "remoteControl/status/read":
		switch {
		case f.waits != "":
			return map[string]any{"status": f.waits}
		case f.stuck != "" && f.enabled:
			return map[string]any{"status": f.stuck}
		case f.enabled:
			return map[string]any{"status": "connected"}
		}
		return map[string]any{"status": "disabled"}
	}
	return map[string]any{}
}

func (f *fakeCodex) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.methods {
		if m == method {
			n++
		}
	}
	return n
}

// remoteCodex is an active visit of a Codex launched for remote control.
func remoteCodex(t *testing.T) *server {
	t.Helper()
	poll, wait, connect := remotePoll, remoteLinkWait, codexConnectWait
	remotePoll, remoteLinkWait, codexConnectWait = 5*time.Millisecond, time.Second, 100*time.Millisecond
	t.Cleanup(func() { remotePoll, remoteLinkWait, codexConnectWait = poll, wait, connect })
	s := watched(t, startIdleNative(t))
	s.config = config{Harness: harness.NativeCodex, RemoteName: codexRemoteName, SignInDirectory: "/sign-in",
		RolloutMaxBytes: 1 << 20}
	return s
}

// switchOn asks as the command line does, until the status is settled.
func switchOn(t *testing.T, s *server) harness.RemoteStatus {
	t.Helper()
	var status harness.RemoteStatus
	// As long as an attempt lasts: after one that the gateway refused, Codex
	// waits for seconds before it tries again.
	if !testutil.Eventually(remoteLinkWait+5*time.Second, func() bool {
		r := s.remoteOn()
		if r.Remote == nil {
			t.Fatalf("remote-on: %+v", r)
		}
		status = *r.Remote
		return status.Settled() && status.State != harness.RemoteSignIn
	}) {
		t.Fatalf("still %s", status.State)
	}
	return status
}

func TestCodexRemoteControlMakesACodeForEachRequest(t *testing.T) {
	f := newFakeCodex(t)
	s := remoteCodex(t)
	if r := s.remoteOn(); r.Remote == nil || r.Remote.State != harness.RemoteSignIn {
		t.Fatalf("before the sign-in: %+v", r)
	}
	if f.called("remoteControl/enable") != 0 {
		t.Fatal("switched on without a sign-in")
	}
	write(t, filepath.Join(codexHome, "auth.json"), `{"auth_mode":"chatgpt","tokens":{"access_token":"fixture"}}`)
	for _, want := range []string{"AAAA-0001", "AAAA-0002"} {
		status := switchOn(t, s)
		if status.State != harness.RemoteOn || status.Pairing == nil || status.Pairing.Code != want ||
			status.Pairing.Scan != "0410" || status.Validate(harness.NativeCodex) != nil {
			t.Fatalf("status %s, pairing %+v, want %s", status.State, status.Pairing, want)
		}
	}
	// The command line asks for a sign-in on the first answer that says so.
	if r := s.remoteOn(); r.Remote == nil || r.Remote.State != harness.RemoteConnecting {
		t.Fatalf("the first answer with a sign-in: %+v", r.Remote)
	}
	ended := func() {
		t.Helper()
		if !testutil.Eventually(10*time.Second, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.remote.cancel == nil
		}) {
			t.Fatal("the attempt didn't end")
		}
	}
	// A code that nobody collected is not given out later.
	ended()
	s.mu.Lock()
	s.remote.at = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	if status := switchOn(t, s); status.Pairing == nil || status.Pairing.Code != "AAAA-0004" {
		t.Fatalf("after an uncollected code: %+v", status.Pairing)
	}
	// Nor is one that came just before it was switched off.
	s.remoteOn()
	ended()
	if r := s.remoteOff(); r.Error != "" || r.Remote.State != harness.RemoteOff || f.called("remoteControl/disable") != 1 {
		t.Fatalf("off: %+v", r)
	}
	if r := s.remoteOn(); r.Remote == nil || r.Remote.State != harness.RemoteConnecting {
		t.Fatalf("after switching off: %+v", r.Remote)
	}
	if status := switchOn(t, s); status.Pairing == nil || status.Pairing.Code != "AAAA-0006" {
		t.Fatalf("on again: %+v", status.Pairing)
	}
	stranger := func(c any) bool { return c != codexClientName }
	if f.called("kept the switch") != 0 || slices.ContainsFunc(f.clients, stranger) {
		t.Errorf("calls %q from %v", f.methods, f.clients)
	}
}

func TestCodexRemoteControlRefusals(t *testing.T) {
	const signedIn = `{"tokens":{"access_token":"fixture"}}`
	for name, tc := range map[string]struct {
		auth, waits, stuck, code string
		state                    harness.RemoteState
		reason                   harness.RemoteReason
	}{
		"an API key": {auth: `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-fixture"}`, state: harness.RemoteUnavailable,
			reason: harness.RemoteReasonCredential},
		"refused by OpenAI": {auth: signedIn, stuck: codexErrored, state: harness.RemoteFailed,
			reason: harness.RemoteReasonRefused},
		"never connected": {auth: signedIn, stuck: codexConnecting, state: harness.RemoteFailed,
			reason: harness.RemoteReasonTimeout},
		"still waiting after earlier refusals": {auth: signedIn, waits: codexErrored, stuck: codexConnecting,
			state: harness.RemoteFailed, reason: harness.RemoteReasonWaiting},
		"refused by OpenAI after earlier refusals": {auth: signedIn, waits: codexErrored, stuck: codexErrored,
			state: harness.RemoteFailed, reason: harness.RemoteReasonRefused},
		"a code of another form": {auth: signedIn, code: "AAAA-1111\x1b[2J", state: harness.RemoteOn},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeCodex(t)
			f.waits, f.stuck, f.code = tc.waits, tc.stuck, tc.code
			s := remoteCodex(t)
			write(t, filepath.Join(codexHome, "auth.json"), tc.auth)
			if status := switchOn(t, s); status.State != tc.state || status.Reason != tc.reason || status.Pairing != nil {
				t.Fatalf("%+v", status)
			}
			// A refusal must not make Codex ask again without its wait.
			if f.called("remoteControl/disable") > 1 {
				t.Errorf("calls %q", f.methods)
			}
		})
	}
	s := remoteCodex(t)
	s.config.RemoteName = ""
	if status := switchOn(t, s); status.State != harness.RemoteUnavailable || status.Reason != harness.RemoteReasonLaunch {
		t.Fatalf("a session started without it: %+v", status)
	}
}

// The agent can enable remote control while the gateway refuses it, and Codex
// then waits before it tries again. The person's request ends that wait, also
// where the agent's enabling hides the error. Codex that is connected, or that
// nobody enabled, is never disabled.
func TestAPersonsRequestEndsCodexsWaitAfterRefusals(t *testing.T) {
	for waits, disabled := range map[string]int{codexErrored: 1, codexConnecting: 1, codexConnected: 0, "": 0} {
		t.Run("status "+waits, func(t *testing.T) {
			f := newFakeCodex(t)
			f.waits, f.enabled = waits, waits != ""
			s := remoteCodex(t)
			write(t, filepath.Join(codexHome, "auth.json"), `{"tokens":{"access_token":"fixture"}}`)
			if status := switchOn(t, s); status.State != harness.RemoteOn || status.Pairing == nil {
				t.Fatalf("%+v", status)
			}
			if n := f.called("remoteControl/disable"); n != disabled {
				t.Errorf("disabled %d times, want %d: %q", n, disabled, f.methods)
			}
		})
	}
}

func TestCodexTurnsThatStillRun(t *testing.T) {
	home, since := testutil.PrivateDir(t), time.Now()
	directory := filepath.Join(home, "sessions", "2026", "12", "19")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	id := func(n int) string { return fmt.Sprintf("01a28fa9-a912-7192-9f82-%012d", n) }
	journal := func(name string, age time.Duration, events ...string) {
		t.Helper()
		var rows string
		for _, event := range events {
			kind, turn, _ := strings.Cut(event, " ")
			rows += fmt.Sprintf(`{"type":"event_msg","payload":{"type":%q,"turn_id":%q}}`+"\n", kind, turn)
		}
		name = filepath.Join(directory, "rollout-2026-12-19T12-00-0"+name+".jsonl")
		write(t, name, rows)
		if err := os.Chtimes(name, since.Add(-age), since.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	journal("0-"+id(1), 0, "task_started 1", "task_complete 1", "task_started 2", "task_complete 1")
	journal("0-"+id(2), 0, "task_started 3", "turn_aborted 3")
	journal("0-"+id(3), time.Hour, "task_started 4")
	journal("0-"+id(4), 0, "task_started 5")
	journal("1-"+id(4)+"_"+id(5), 0, "task_started 6", "task_complete 6")
	running, err := runningCodexTurns(home, launch{at: since}, 1<<20)
	if err != nil || len(running) != 1 || running[id(1)] != "2" {
		t.Fatalf("running: %v %v", running, err)
	}
}

// visitWithCompanion is an active visit whose terminal and second process run
// the two scripts.
func visitWithCompanion(t *testing.T, terminal, second string) (*server, *companion) {
	t.Helper()
	// Both watchers end before the test restores the bounds that they read.
	var watchers sync.WaitGroup
	t.Cleanup(watchers.Wait)
	cmd := exec.Command("/bin/sh", "-c", second)
	c, err := startCompanion(cmd, nil, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.kill(); <-c.done })
	native := startNative(t, terminal, time.Time{})
	s := &server{native: native, companion: c, life: lifecycle{phase: phaseActive}, threadID: selected,
		done: make(chan struct{}), config: config{Harness: harness.NativeCodex}, reports: &firstBytes{},
		diagnostics: &firstBytes{}}
	watchers.Go(func() { s.watchCompanion(c) })
	watchers.Go(func() { s.watch(native, s.endLogin) })
	return s, c
}

// gone reports whether c and its whole group ended. A killed child still counts
// as running until the system reaps it, shortly after c's own exit.
func gone(c *companion) bool {
	return c.exited(10*time.Second) && testutil.Eventually(10*time.Second, func() bool {
		return syscall.Kill(-c.cmd.Process.Pid, 0) != nil
	})
}

// Whatever ends the visit ends both processes, and neither outlives the other.
func TestTheTerminalAndItsCompanionEndTogether(t *testing.T) {
	previous := companionExit
	companionExit = 200 * time.Millisecond
	t.Cleanup(func() { companionExit = previous })
	const stubborn = "trap '' TERM; while :; do sleep 1; done"
	for name, tc := range map[string]struct {
		terminal, second string
		drive            func(*server)
		cause            exitCause
	}{
		"the terminal exits":       {terminal: "sleep 0.3", second: stubborn, drive: func(*server) {}, cause: causeSelf},
		"the second process exits": {terminal: ignoresQuit, second: "sleep 0.3", drive: func(*server) {}, cause: causeFailed},
		"a cancel": {terminal: ignoresQuit, second: stubborn, drive: func(s *server) { s.stop(evTerminate) },
			cause: causeTerminated},
		"the deadline": {terminal: ignoresQuit, second: stubborn, drive: func(s *server) { s.stop(evDeadline) },
			cause: causeDeadline},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := visitWithCompanion(t, tc.terminal, tc.second)
			tc.drive(s)
			select {
			case <-s.done:
			case <-time.After(10 * time.Second):
				t.Fatal("the visit did not end")
			}
			if !gone(c) {
				t.Error("the second process still runs")
			}
			select {
			case <-s.native.Done():
			default:
				t.Error("the terminal still runs")
			}
			if s.life.cause != tc.cause {
				t.Errorf("cause %d, want %d", s.life.cause, tc.cause)
			}
		})
	}
	t.Run("a stop", func(t *testing.T) {
		completedCodexTurn(t)
		setQuitWait(t, 300*time.Millisecond)
		s, c := visitWithCompanion(t, ignoresQuit, stubborn)
		if r := quiesceWithin(t, s, 15*time.Second); r.State != harness.NativeStopped || r.Error != "" ||
			r.Exit.Reason != string(nativepty.ForcedStop) {
			t.Fatalf("%+v", r)
		}
		if !gone(c) {
			t.Error("the second process still runs after a stop")
		}
	})
}

func TestACompanionThatFailsToStartSaysWhy(t *testing.T) {
	_, err := startCompanion(exec.Command("/bin/sh", "-c", "echo no such option; exit 2"), nil,
		func() bool { return false })
	if err == nil || !strings.Contains(err.Error(), "no such option") {
		t.Fatalf("%v", err)
	}
	previous := companionStart
	companionStart = 200 * time.Millisecond
	t.Cleanup(func() { companionStart = previous })
	if _, err = startCompanion(exec.Command("/bin/sh", "-c", ignoresQuit), nil, func() bool { return false }); err == nil {
		t.Fatal("a companion that never became ready started")
	}
}
