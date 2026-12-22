package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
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
	codexConnected  = "connected"
	codexConnecting = "connecting"
	codexErrored    = "errored"
	codexEphemeral  = "ephemeral"
	codexThreadID   = "threadId"
	// Ends the handshake, in which a client asks for experimental methods.
	codexInitialized  = "initialized"
	codexExperimental = "experimentalApi"
)

// codexServerArguments start the app server with every setting in args, the
// terminal's arguments, so a conversation that a phone starts has the same
// instructions, connections and permissions.
func codexServerArguments(args []string) []string {
	// By default Codex's WebSocket client refuses a proxy with an https
	// address, which Docker's gateway has. With this setting it resolves the
	// proxy variables itself and accepts one.
	settings := codexSettings(args)
	if !slices.Contains(settings, codexFullAccess[1]) {
		settings = append(slices.Clone(codexFullAccess), settings...)
	}
	return append(append([]string{"app-server", "--listen", "unix://" + codexSocket()}, settings...),
		codexConfigFlag, "features.respect_system_proxy=true")
}

// codexSettings are the settings in args as configuration overrides, which
// every command of Codex takes.
func codexSettings(args []string) []string {
	var settings []string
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
		settings = append(settings, codexConfigFlag, setting(value))
	}
	return settings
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
//
// After a refusal Codex waits before it tries again, for up to as long as
// remoteLinkWait. The agent can have caused refusals while the gateway's switch
// was off. Switching off in Codex ends that wait, and switching on again doesn't:
// it only makes Codex report "connecting" instead of the error. So each request
// switches it off once, when Codex reports an error or connects for too long.
func (s *server) codexConnect(ctx context.Context) harness.RemoteStatus {
	failed := harness.RemoteStatus{State: harness.RemoteFailed, Reason: harness.RemoteReasonTimeout}
	client, err := dialCodex(ctx, codexSocket())
	if err != nil {
		return failed
	}
	defer client.close()
	ephemeral := map[string]any{codexEphemeral: true}
	restarted := false
	for began := time.Now(); time.Since(began) < remoteLinkWait; {
		var status struct {
			Status string `json:"status"`
		}
		if client.call("remoteControl/status/read", nil, &status) != nil {
			return failed
		}
		refused := status.Status == codexErrored
		switch {
		case status.Status == codexConnected:
			return harness.RemoteStatus{State: harness.RemoteOn, Pairing: codexPairing(client)}
		case !restarted && (refused || status.Status == codexConnecting && time.Since(began) > codexConnectWait):
			// The next poll switches it on. At once, Codex could miss that it
			// was off. A connection that came up since the status was read
			// comes up again then, for the same device.
			restarted = client.call("remoteControl/disable", ephemeral, nil) == nil
			if refused {
				failed.Reason = harness.RemoteReasonWaiting
			}
		case refused:
			// The answer to this request's own attempt. Codex may not have
			// read a sign-in that just arrived, so it is final only at the bound.
			failed.Reason = harness.RemoteReasonRefused
		case status.Status != codexConnecting:
			if client.call("remoteControl/enable", ephemeral, nil) != nil {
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

// runningCodexTurns are the turns that still run in the conversations that
// home's Codex wrote to after its launch, by thread. With a phone there can be
// several.
func runningCodexTurns(home string, launched launch, maxBytes int64) (map[string]string, error) {
	rollouts, err := harness.CodexRollouts(home)
	if err != nil {
		return nil, err
	}
	running := map[string]string{}
	for _, rollout := range rollouts {
		if rollout.Superseded || rollout.Written.Before(launched.at) {
			continue
		}
		data, _, err := readNativeFile(home, rollout.Path, maxBytes)
		if err != nil {
			return nil, err
		}
		for line := range bytes.SplitSeq(data[min(launched.lengths[rollout.Path], int64(len(data))):], []byte{'\n'}) {
			var row struct {
				Type    string `json:"type"`
				Payload struct {
					Type string `json:"type"`
					Turn string `json:"turn_id"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &row) != nil || row.Type != codexEventRow {
				continue
			}
			switch row.Payload.Type {
			case "task_started":
				running[rollout.ThreadID] = row.Payload.Turn
			case "task_complete", "turn_aborted":
				if row.Payload.Turn == running[rollout.ThreadID] {
					delete(running, rollout.ThreadID)
				}
			}
		}
	}
	return running, nil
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
	s.mu.Lock()
	launched := s.launched
	s.mu.Unlock()
	for ctx.Err() == nil {
		running, err := runningCodexTurns(codexHome, launched, s.config.RolloutMaxBytes)
		for thread, turn := range running {
			_ = client.call("turn/interrupt", map[string]any{codexThreadID: thread, "turnId": turn}, nil)
		}
		if err == nil && len(running) == 0 {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}
