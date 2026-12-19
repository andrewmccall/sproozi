package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// Codex serves a phone and a terminal at once only from its app server, so a
// Codex launched for remote control runs as two processes: the app server on a
// private socket, and the terminal connected to it (ADR 0098). Recorded with
// Codex 0.178.0.

// codexSocket is the app server's socket, in the supervisor's own directory,
// which only the sandbox's user can open.
func codexSocket() string { return filepath.Join(filepath.Dir(socketPath), "codex.sock") }

// codexConfigFlag is Codex's configuration override.
const codexConfigFlag = "-c"

// codexEnableFlag switches on one of Codex's features.
const codexEnableFlag = "--enable"

// codexEventRow is the type of a journal row that reports a turn's progress.
const codexEventRow = "event_msg"

// Words of the app server's protocol.
const (
	codexConnected = "connected"
	codexErrored   = "errored"
	codexEphemeral = "ephemeral"
	codexThreadID  = "threadId"
)

// codexServerArguments start the app server with every setting in args, the
// terminal's arguments, so a conversation that a phone starts has the same
// instructions and connections. Permissions are the server's alone: a
// terminal connected to one refuses to set them.
func codexServerArguments(args []string) []string {
	server := []string{"app-server", "--listen", "unix://" + codexSocket()}
	for i := 0; i < len(args) && args[i] != "--" && args[i] != "resume"; i++ {
		name, value, joined := strings.Cut(args[i], "=")
		if strings.HasPrefix(args[i], codexConfigFlag) || strings.HasPrefix(args[i], "-m") {
			name, value = args[i][:2], strings.TrimPrefix(args[i][2:], "=")
			joined = value != ""
		}
		var setting func(string) string
		switch name {
		case codexConfigFlag, configFlag:
			setting = func(v string) string { return v }
		case "-m", "--model":
			setting = func(v string) string { return "model=" + strconv.Quote(v) }
		case codexEnableFlag, "--disable":
			setting = func(v string) string { return "features." + v + "=" + strconv.FormatBool(name == codexEnableFlag) }
		default:
			continue
		}
		if !joined && i+1 < len(args) {
			i++
			value = args[i]
		}
		server = append(server, codexConfigFlag, setting(value))
	}
	// By default Codex's WebSocket client refuses a proxy with an https
	// address, which Docker's gateway has. With this setting it resolves the
	// proxy variables itself and accepts one.
	return append(server, codexConfigFlag, "features.respect_system_proxy=true",
		codexConfigFlag, `sandbox_mode="danger-full-access"`, codexConfigFlag, `approval_policy="never"`)
}

// startCodexServer starts the app server of a launch for remote control, and
// nothing for any other.
func startCodexServer(c config, args, env []string, login *loginSync) (*companion, error) {
	if c.RemoteName == "" {
		return nil, nil
	}
	cmd := exec.Command(codexExecutable, codexServerArguments(args)...)
	cmd.Env, cmd.Dir = env, workspace
	held := useInstallation(c)
	server, err := startCompanion(cmd, login, codexServes)
	if err != nil {
		if held != nil {
			_ = held.Close()
		}
		return nil, fmt.Errorf("start Codex's app server: %w", err)
	}
	if held != nil {
		go func() {
			<-server.done
			_ = held.Close()
		}()
	}
	return server, nil
}

// codexServes reports that the app server takes connections.
func codexServes() bool {
	conn, err := net.DialTimeout("unix", codexSocket(), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

var codexRemote = &remoteAdapter{attach: codexAttach, detach: codexDetach,
	signedIn: func() bool { return codexSignedInAs() != codexSignedOut }}

// codexSignIn is how Codex is signed in, by its own file.
type codexSignIn int

const (
	codexSignedOut codexSignIn = iota
	codexChatGPT
	// codexKey: with an API key, which OpenAI refuses for remote control.
	codexKey
)

func codexSignedInAs() codexSignIn {
	codex, _ := harness.Managed(harness.NativeCodex)
	data, _, err := readNativeFile(codexHome, codex.SignInFile, maxSignInBytes)
	if err != nil {
		return codexSignedOut
	}
	var stored struct {
		Key    string `json:"OPENAI_API_KEY"`
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	switch {
	case json.Unmarshal(data, &stored) != nil:
		return codexSignedOut
	case stored.Tokens.AccessToken != "":
		return codexChatGPT
	case stored.Key != "":
		return codexKey
	}
	return codexSignedOut
}

// codexAttach waits for a ChatGPT sign-in, switches remote control on in the
// app server and makes a pairing code.
func codexAttach(ctx context.Context, s *server) harness.RemoteStatus {
	for signed := codexSignedInAs(); signed != codexChatGPT; signed = codexSignedInAs() {
		if signed == codexKey {
			return harness.RemoteUnoffered(harness.RemoteReasonCredential)
		}
		if !s.remotePause(ctx) {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	s.mu.Lock()
	s.remote.status = harness.RemoteStatus{State: harness.RemoteConnecting}
	s.mu.Unlock()
	status := s.codexConnect(ctx)
	if ctx.Err() != nil {
		return harness.RemoteStatus{State: harness.RemoteOff}
	}
	return status
}

// codexConnect asks the app server to connect until it has. ephemeral keeps
// the switch out of Codex's own state, so that only a person's next request
// turns it on again.
func (s *server) codexConnect(ctx context.Context) harness.RemoteStatus {
	failed := harness.RemoteStatus{State: harness.RemoteFailed, Reason: harness.RemoteReasonTimeout}
	client, err := dialCodex(ctx, codexSocket())
	if err != nil {
		return failed
	}
	defer client.close()
	for until := time.Now().Add(remoteLinkWait); time.Now().Before(until); {
		var status struct {
			Status string `json:"status"`
		}
		if client.call("remoteControl/status/read", nil, &status) != nil {
			return failed
		}
		switch status.Status {
		case codexConnected:
			return harness.RemoteStatus{State: harness.RemoteOn, Pairing: codexPairing(client)}
		case "connecting":
		default:
			// Codex may not have read a sign-in that just arrived, so a
			// refusal is final only at the bound.
			err = client.call("remoteControl/enable", map[string]any{codexEphemeral: true}, nil)
			if err != nil || status.Status == codexErrored {
				failed.Reason = harness.RemoteReasonRefused
			}
		}
		if !s.remotePause(ctx) {
			return failed
		}
	}
	return failed
}

// codexPairing makes a code that pairs a phone, or returns nil when Codex
// gives none in the form that Sproozi passes on.
func codexPairing(client *codexClient) *harness.RemotePairing {
	var made struct {
		Scan    string `json:"pairingCode"`
		Code    string `json:"manualPairingCode"`
		Expires int64  `json:"expiresAt"`
	}
	if client.call("remoteControl/pairing/start", map[string]any{"manualCode": true}, &made) != nil || made.Expires <= 0 {
		return nil
	}
	pairing := &harness.RemotePairing{Code: made.Code, Scan: made.Scan, Expires: time.Unix(made.Expires, 0)}
	status := harness.RemoteStatus{State: harness.RemoteOn, Pairing: pairing}
	if status.Validate(harness.NativeCodex) != nil {
		return nil
	}
	return pairing
}

func codexDetach(ctx context.Context) {
	client, err := dialCodex(ctx, codexSocket())
	if err != nil {
		return
	}
	defer client.close()
	_ = client.call("remoteControl/disable", map[string]any{codexEphemeral: true}, nil)
}

// codexThread is a conversation in Codex's home, by its journal.
type codexThread struct {
	id      string
	written time.Time
	// person: started at the terminal or on a phone, not by Codex itself.
	person bool
	// turn is its last turn; running, that nothing ended it.
	turn    string
	running bool
}

// codexThreads reads the conversations of home. With a phone there can be
// several, and each can have a turn running at once.
func codexThreads(home string, maxBytes int64) ([]codexThread, error) {
	var threads []codexThread
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(name) != ".jsonl" {
			return nil
		}
		relative, err := filepath.Rel(home, name)
		if err != nil {
			return err
		}
		data, _, err := readNativeFile(home, relative, maxBytes)
		if err != nil {
			return err
		}
		// Read after the rows, so a later row is never missed.
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if !bytes.HasSuffix(data, []byte{'\n'}) {
			return errJournalRowIncomplete
		}
		thread := codexThreadOf(data)
		thread.written = info.ModTime()
		threads = append(threads, thread)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return threads, err
}

func codexThreadOf(journal []byte) codexThread {
	var thread codexThread
	for line := range bytes.SplitSeq(journal, []byte{'\n'}) {
		var row struct {
			Type    string `json:"type"`
			Payload struct {
				ID     string          `json:"id"`
				Source json.RawMessage `json:"source"`
				Type   string          `json:"type"`
				Turn   string          `json:"turn_id"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		p := row.Payload
		switch {
		case row.Type == "session_meta" && thread.id == "":
			// The app server calls its clients' conversations vscode. One
			// that Codex started itself has an object here.
			source := string(p.Source)
			thread.id, thread.person = p.ID, source == "" || source == `"cli"` || source == `"vscode"`
		case row.Type != codexEventRow:
		case p.Type == "task_started":
			thread.turn, thread.running = p.Turn, true
		case (p.Type == "task_complete" || p.Type == "turn_aborted") && p.Turn == thread.turn:
			thread.running = false
		}
	}
	return thread
}

// settledCodexThread is the conversation that a stop of a visit launched for
// remote control keeps: selected, or else the one a person used last. No other
// conversation may have a turn running, since the stop would cut it.
func settledCodexThread(home, selected string, maxBytes int64) (string, error) {
	threads, err := codexThreads(home, maxBytes)
	if err != nil {
		return "", err
	}
	var last codexThread
	for _, thread := range threads {
		if thread.running {
			return "", errCodexUnsettled
		}
		if thread.person && thread.turn != "" && thread.written.After(last.written) {
			last = thread
		}
	}
	if selected != "" {
		return selected, nil
	}
	return last.id, nil
}

// interruptCodex interrupts the turns that still run, such as a phone's, once
// the terminal ended by itself, so that each ends in its journal and the
// conversation is kept. It gives up after companionExit.
func (s *server) interruptCodex() {
	ctx, cancel := context.WithTimeout(context.Background(), companionExit)
	defer cancel()
	client, err := dialCodex(ctx, codexSocket())
	if err != nil {
		return
	}
	defer client.close()
	for ctx.Err() == nil {
		threads, err := codexThreads(codexHome, s.config.RolloutMaxBytes)
		running := err != nil
		for _, thread := range threads {
			if thread.running {
				running = true
				_ = client.call("turn/interrupt", map[string]any{codexThreadID: thread.id, "turnId": thread.turn}, nil)
			}
		}
		if !running {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}
