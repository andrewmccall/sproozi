package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
)

// remoteAdapter is how a harness's remote control is switched on and off
// while it runs (ADR 0098). connect and disconnect have the terminal to
// themselves and return once the harness took the request; errNotAtPrompt
// says that it shows something else, and that nothing typed was left behind.
type remoteAdapter struct {
	// signedIn reports that the harness's own sign-in is stored.
	signedIn func() bool
	// dialog reports that, by the harness's own record, process pid waits
	// for an answer, so nothing is typed. connect and disconnect still check
	// what the terminal shows.
	dialog     func(pid int) bool
	connect    func(context.Context, *nativepty.Typist) error
	disconnect func(context.Context, *nativepty.Typist) error
	// refused reads the harness's report, in what it printed since connect,
	// that it could not connect.
	refused func(output []byte) bool
	// link is the vendor's address of the session that process pid has
	// connected, or empty.
	link func(pid int) string
}

// errNotAtPrompt reports a terminal that shows something else than the
// harness's prompt, such as a dialog.
var errNotAtPrompt = errors.New("harness is not at its prompt")

// remoteControl is the running execution's remote control. server.mu guards
// it; remoteAction serialises the operations that change it.
type remoteControl struct {
	// used: it was switched on in this execution, so a stop lets input from
	// the vendor's app settle as it does a person's.
	used bool
	// cancel and ended belong to the attempt in progress, if any.
	cancel context.CancelFunc
	ended  chan struct{}
	// status is where the attempt stands, or how the last one failed, at.
	status harness.RemoteStatus
	at     time.Time
}

// Bounds of an attempt; tests replace them.
var (
	// remotePoll is how often an attempt looks for the sign-in and the link.
	remotePoll = 500 * time.Millisecond
	// remoteQuiet is how long the person must not have typed before the
	// supervisor does.
	remoteQuiet = 2 * time.Second
	// remotePromptWait bounds the wait for the harness's prompt after the
	// sign-in, and remoteLinkWait the wait for the vendor's answer.
	remotePromptWait = 5 * time.Minute
	remoteLinkWait   = 30 * time.Second
	// remoteOffWait bounds asking the harness to disconnect.
	remoteOffWait = 15 * time.Second
	// remoteKeyWait is how long the harness has to draw what a key changes.
	remoteKeyWait = 3 * time.Second
	// remoteFailureKept is how long a failure is reported before switching on
	// again starts another attempt; the caller polls more often.
	remoteFailureKept = 10 * time.Second
)

// remoteOn switches remote control on, or reports where that stands.
func (s *server) remoteOn() response {
	s.remoteAction.Lock()
	defer s.remoteAction.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := response{Op: harness.NativeRemoteOn, State: s.life.phase.wire()}
	if s.life.phase != phaseActive || s.pastDeadline() {
		r.Error = inactiveError
		return r
	}
	status := s.remoteStatus()
	r.Remote = &status
	return r
}

// remoteStatus starts an attempt unless remote control is on, can't be, or
// has one in progress. The caller holds s.mu and s.remoteAction.
func (s *server) remoteStatus() harness.RemoteStatus {
	c := s.config
	if reason := harness.UnofferedRemote(c.Harness, c.SignInDirectory != "", c.Task, c.RemoteName); reason != "" {
		return harness.RemoteUnoffered(reason)
	}
	adapter, err := adapterFor(c.Harness)
	if err != nil || adapter.remote == nil {
		return harness.RemoteUnoffered(harness.RemoteReasonHarness)
	}
	if link := adapter.remote.link(s.native.PID()); link != "" {
		return harness.RemoteStatus{State: harness.RemoteOn, Link: link}
	}
	if s.remote.cancel != nil ||
		s.remote.status.State == harness.RemoteFailed && time.Since(s.remote.at) < remoteFailureKept {
		return s.remote.status
	}
	state := harness.RemoteSignIn
	if adapter.remote.signedIn() {
		state = harness.RemoteConnecting
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	s.remote = remoteControl{used: true, cancel: cancel, ended: ended, status: harness.RemoteStatus{State: state}}
	go func() {
		defer close(ended)
		defer cancel()
		status := s.connectRemote(ctx, adapter.remote, s.native)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.remote.cancel, s.remote.status, s.remote.at = nil, status, time.Now()
	}()
	return s.remote.status
}

// connectRemote waits for the sign-in, then for the harness's prompt, asks
// the harness to connect and waits for the link. It returns how that ended.
func (s *server) connectRemote(ctx context.Context, r *remoteAdapter, n *nativepty.Supervisor) harness.RemoteStatus {
	failed := func(reason harness.RemoteReason) harness.RemoteStatus {
		return harness.RemoteStatus{State: harness.RemoteFailed, Reason: reason}
	}
	pause := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-n.Done():
			return false
		case <-time.After(remotePoll):
			return true
		}
	}
	// A person signs in at their own pace, so this has no bound of its own.
	for !r.signedIn() {
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	s.mu.Lock()
	s.remote.status = harness.RemoteStatus{State: harness.RemoteConnecting}
	s.mu.Unlock()
	var typed uint64
	for until := time.Now().Add(remotePromptWait); ; {
		// The person may have switched it on in the terminal.
		if link := r.link(n.PID()); link != "" {
			return harness.RemoteStatus{State: harness.RemoteOn, Link: link}
		}
		err := errNotAtPrompt
		if s.quietFor(remoteQuiet) && !r.dialog(n.PID()) {
			typed = n.Offset()
			err = n.Compose(func(t *nativepty.Typist) error { return r.connect(ctx, t) })
		}
		if err == nil {
			break
		}
		if !errors.Is(err, errNotAtPrompt) && !errors.Is(err, nativepty.ErrInputBusy) || time.Now().After(until) {
			return failed(harness.RemoteReasonTerminal)
		}
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	for until := time.Now().Add(remoteLinkWait); time.Now().Before(until); {
		if link := r.link(n.PID()); link != "" {
			return harness.RemoteStatus{State: harness.RemoteOn, Link: link}
		}
		if r.refused(n.Since(typed)) {
			return failed(harness.RemoteReasonRefused)
		}
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	return failed(harness.RemoteReasonTimeout)
}

// quietFor reports that nobody typed into the terminal for d.
func (s *server) quietFor(d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.lastInputAt) >= d
}

// remoteOff ends an attempt in progress and asks the harness to disconnect.
// It is a courtesy to the vendor's list: the gateway refuses the requests
// whatever the harness does.
func (s *server) remoteOff() response {
	s.remoteAction.Lock()
	defer s.remoteAction.Unlock()
	s.mu.Lock()
	r := response{Op: harness.NativeRemoteOff, State: s.life.phase.wire()}
	if s.life.phase != phaseActive {
		r.Error = inactiveError
		s.mu.Unlock()
		return r
	}
	n, kind, cancel, ended := s.native, s.config.Harness, s.remote.cancel, s.remote.ended
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-ended
	}
	r.Remote = &harness.RemoteStatus{State: harness.RemoteOff}
	adapter, err := adapterFor(kind)
	if err != nil || adapter.remote == nil {
		return r
	}
	ctx, stop := context.WithTimeout(context.Background(), remoteOffWait)
	defer stop()
	for asked := false; ctx.Err() == nil && adapter.remote.link(n.PID()) != ""; {
		if !asked && !adapter.remote.dialog(n.PID()) {
			err = n.Compose(func(t *nativepty.Typist) error { return adapter.remote.disconnect(ctx, t) })
			if err != nil && !errors.Is(err, errNotAtPrompt) && !errors.Is(err, nativepty.ErrInputBusy) {
				break
			}
			asked = err == nil
		}
		select {
		case <-ctx.Done():
		case <-n.Done():
			return r
		case <-time.After(remotePoll):
		}
	}
	return r
}

// endRemote ends an attempt in progress as input is gated, and lets a prompt
// the vendor's app just sent settle as a person's does. The caller holds s.mu.
func (s *server) endRemote() {
	if s.remote.cancel != nil {
		s.remote.cancel()
	}
	if s.remote.used {
		s.inputGeneration++
		s.lastInputAt = time.Now()
	}
}

// shownText is terminal output without control sequences and white space, so
// a text is found however the harness laid it out.
func shownText(output []byte) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return -1
		}
		return r
	}, harness.StripTerminalControl(string(output)))
}

func shows(texts ...string) func([]byte) bool {
	return func(output []byte) bool {
		shown := shownText(output)
		for _, text := range texts {
			if strings.Contains(shown, shownText([]byte(text))) {
				return true
			}
		}
		return false
	}
}

// Claude Code's own command for remote control, recorded with 2.1.348. It
// takes no argument here: a name after it is also sent to the model as a
// prompt, so the launch names the session instead (--name).
const claudeRemoteCommand = "/remote-control"

// What the command's menu entry says while remote control is off, and while
// it is on or failed.
const (
	claudeRemoteOffered   = "Control this session from"
	claudeRemoteConnected = "Disconnect Remote Control"
)

const (
	keyUp        = "\x1b[A"
	keyEnter     = "\r"
	keyStash     = "\x13" // Ctrl-S puts a draft aside until the next submission.
	keyBackspace = "\x7f"
)

var claudeRemote = &remoteAdapter{
	signedIn:   claudeSignedIn,
	dialog:     claudeDialog,
	connect:    claudeConnect,
	disconnect: claudeDisconnect,
	refused:    shows("/rc failed", "Remote Control requires", "Session creation failed"),
	link:       claudeRemoteLink,
}

// claudeSignedIn reports a claude.ai sign-in in Claude Code's own file.
func claudeSignedIn() bool {
	claude, _ := harness.Managed(harness.NativeClaude)
	data, err := os.ReadFile(filepath.Join(claudeHome, claude.SignInFile))
	if err != nil {
		return false
	}
	var stored struct {
		Account struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	return json.Unmarshal(data, &stored) == nil && stored.Account.AccessToken != ""
}

// claudeDialog reports a status record that names an open dialog.
func claudeDialog(pid int) bool {
	record, err := claudeStatusOf(claudeHome, pid)
	return err == nil && record.Status == claudeStatusWaiting
}

// claudeRemoteLink is the address of the remote session process pid reports
// in its status record.
func claudeRemoteLink(pid int) string {
	record, err := claudeStatusOf(claudeHome, pid)
	if err != nil || !claudeRemoteID.MatchString(record.Bridge) {
		return ""
	}
	return "https://claude.ai/code/" + record.Bridge
}

var claudeRemoteID = regexp.MustCompile(`^session_[A-Za-z0-9]{1,64}$`)

// claudeCommand puts the person's draft aside, pastes the remote-control
// command and waits for Claude Code's menu to offer it, which it does only at
// its prompt. Anything else that shows, such as a dialog, gets no Enter and
// loses what was pasted. Claude Code brings the draft back after the command.
func claudeCommand(ctx context.Context, t *nativepty.Typist) (string, error) {
	if err := t.Send(keyStash); err != nil {
		return "", err
	}
	if err := pauseKeys(ctx); err != nil {
		return "", err
	}
	if err := t.Send("\x1b[200~" + claudeRemoteCommand + "\x1b[201~"); err != nil {
		return "", err
	}
	entry := ""
	found, err := t.Expect(ctx, remoteKeyWait, func(output []byte) bool {
		for _, text := range []string{claudeRemoteConnected, claudeRemoteOffered} {
			if shows(text)(output) {
				entry = text
				return true
			}
		}
		return false
	})
	if found && err == nil {
		return entry, pauseKeys(ctx)
	}
	return "", errors.Join(err, t.Send(strings.Repeat(keyBackspace, len(claudeRemoteCommand))), errNotAtPrompt)
}

func claudeConnect(ctx context.Context, t *nativepty.Typist) error {
	entry, err := claudeCommand(ctx, t)
	if err != nil {
		return err
	}
	if entry == claudeRemoteOffered {
		return t.Send(keyEnter)
	}
	// An earlier attempt failed: end it, so that the next try connects.
	return errors.Join(claudeEnd(ctx, t), errNotAtPrompt)
}

func claudeDisconnect(ctx context.Context, t *nativepty.Typist) error {
	entry, err := claudeCommand(ctx, t)
	if err != nil {
		return err
	}
	if entry == claudeRemoteOffered {
		// Already off: take the command back.
		return t.Send(strings.Repeat(keyBackspace, len(claudeRemoteCommand)))
	}
	return claudeEnd(ctx, t)
}

// claudeEnd submits the command while remote control is on or failed, and
// chooses "Disconnect this session" in its dialog: the first entry, where the
// last is selected. Only a connected session's dialog has the QR code entry.
func claudeEnd(ctx context.Context, t *nativepty.Typist) error {
	if err := t.Send(keyEnter); err != nil {
		return err
	}
	if open, err := t.Expect(ctx, remoteKeyWait, shows("Disconnect this session")); err != nil || !open {
		return errors.Join(err, errNotAtPrompt)
	}
	connected, err := t.Expect(ctx, keyPause, shows("Show QR code"))
	if err != nil {
		return err
	}
	keys := []string{keyUp, keyEnter}
	if connected {
		keys = []string{keyUp, keyUp, keyEnter}
	}
	for _, key := range keys {
		if err = errors.Join(pauseKeys(ctx), t.Send(key)); err != nil {
			return err
		}
	}
	return nil
}

// keyPause separates keys: a harness takes keys that arrive together for a
// paste.
const keyPause = 300 * time.Millisecond

func pauseKeys(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(keyPause):
		return nil
	}
}
