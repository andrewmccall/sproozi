package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// knowsAccount reports that the harness has read the account it is signed
	// in to, which decides whether it offers remote control.
	knowsAccount func() bool
	// dialog reports that, by the harness's own record, process pid waits
	// for an answer, so nothing is typed. connect and disconnect still check
	// what the terminal shows.
	dialog func(pid int) bool
	// busy reports that process pid runs a turn.
	busy       func(pid int) bool
	connect    func(context.Context, *nativepty.Typist) error
	disconnect func(context.Context, *nativepty.Typist) error
	// refused reads the harness's report, in what it printed since connect,
	// that it could not connect.
	refused func(output []byte) bool
	// unknown reads there that the gateway answered RemoteUnknownStatus.
	unknown func(output []byte) bool
	// link is the vendor's address of the session that process pid has
	// connected, or empty.
	link func(pid int) string
	// attach and detach replace all of the above but signedIn for a
	// harness that a companion process switches without its terminal. attach
	// returns where its attempt ended, with a new pairing code when it is on.
	attach func(context.Context, *server) harness.RemoteStatus
	detach func(context.Context)
}

// errNotAtPrompt reports a terminal that shows something else than the
// harness's prompt, such as a dialog.
var errNotAtPrompt = errors.New("harness is not at its prompt")

// errTurnRuns reports a harness that can't look again before its turn ends.
var errTurnRuns = errors.New("harness runs a turn")

// errNotOffered reports a harness that doesn't offer remote control at its
// prompt. connect has made it look again, so one more try tells.
var errNotOffered = errors.New("harness does not offer remote control")

// remoteControl is the running execution's remote control. server.mu guards
// it; remoteAction serialises the operations that change it.
type remoteControl struct {
	// used: it was switched on in this execution, so a stop lets input from
	// the vendor's app settle as it does a person's.
	used bool
	// attached: the attempt is the adapter's attach.
	attached bool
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
	// remoteAccountWait bounds the wait for the harness to read its account. It
	// ends while the caller still asks, so the caller learns the reason.
	remoteAccountWait = 30 * time.Second
	// remotePromptWait bounds the wait for the harness's prompt after the
	// sign-in, and remoteLinkWait the wait for the vendor's answer.
	remotePromptWait = 5 * time.Minute
	remoteLinkWait   = 30 * time.Second
	// codexConnectWait is longer than Codex needs to connect, unless it waits
	// after a refusal.
	codexConnectWait = 5 * time.Second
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
	attempt, state := adapter.remote.attach, harness.RemoteSignIn
	if attempt == nil {
		if link := adapter.remote.link(s.native.PID()); link != "" {
			return harness.RemoteStatus{State: harness.RemoteOn, Link: link}
		}
		attempt = func(ctx context.Context, s *server) harness.RemoteStatus {
			return s.connectRemote(ctx, adapter.remote, s.native)
		}
	}
	// The caller acts on the first answer, so it must not ask a person to sign
	// in who has.
	if adapter.remote.signedIn() {
		state = harness.RemoteConnecting
	}
	if status, stands := s.remoteAttempt(); stands {
		return status
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	s.remote = remoteControl{used: true, attached: adapter.remote.attach != nil, cancel: cancel, ended: ended,
		status: harness.RemoteStatus{State: state}}
	go func() {
		defer close(ended)
		defer cancel()
		status := attempt(ctx, s)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.remote.cancel, s.remote.status, s.remote.at = nil, status, time.Now()
	}()
	return s.remote.status
}

// remoteAttempt is where the attempt in progress stands, or how the last one
// ended a moment ago. A status with a pairing code is given out once: the next
// request makes another. The caller holds s.mu.
func (s *server) remoteAttempt() (harness.RemoteStatus, bool) {
	status, recent := s.remote.status, time.Since(s.remote.at) < remoteFailureKept
	switch {
	case s.remote.cancel != nil:
		return status, true
	case status.State == harness.RemoteOn:
		s.remote.status = harness.RemoteStatus{}
		return status, recent && s.remote.attached
	case status.State == harness.RemoteFailed, status.State == harness.RemoteUnavailable:
		return status, recent
	}
	return status, false
}

// connectRemote waits for the sign-in, then for the harness's prompt, asks
// the harness to connect and waits for the link. It returns how that ended.
func (s *server) connectRemote(ctx context.Context, r *remoteAdapter, n *nativepty.Supervisor) harness.RemoteStatus {
	failed := func(reason harness.RemoteReason) harness.RemoteStatus {
		return harness.RemoteStatus{State: harness.RemoteFailed, Reason: reason}
	}
	pause := func() bool { return s.remotePause(ctx) }
	// A person signs in at their own pace, so this has no bound of its own.
	for !r.signedIn() {
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	s.mu.Lock()
	s.remote.status = harness.RemoteStatus{State: harness.RemoteConnecting}
	s.mu.Unlock()
	for until := time.Now().Add(remoteAccountWait); !r.knowsAccount(); {
		if time.Now().After(until) {
			return failed(harness.RemoteReasonTimeout)
		}
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	var typed uint64
	lookedAgain, awaitTurn := false, false
	for until := time.Now().Add(remotePromptWait); ; {
		// The person may have switched it on in the terminal.
		if link := r.link(n.PID()); link != "" {
			return harness.RemoteStatus{State: harness.RemoteOn, Link: link}
		}
		err := errNotAtPrompt
		if s.quietFor(remoteQuiet) && !r.dialog(n.PID()) && (!awaitTurn || !r.busy(n.PID())) {
			typed = n.Offset()
			err = n.Compose(func(t *nativepty.Typist) error { return r.connect(ctx, t) })
		}
		if err == nil {
			break
		}
		if errors.Is(err, errTurnRuns) {
			awaitTurn, err = true, errNotAtPrompt
		}
		if errors.Is(err, errNotOffered) && !lookedAgain {
			lookedAgain, err = true, errNotAtPrompt
		}
		if errors.Is(err, errNotOffered) {
			return failed(harness.RemoteReasonRefused)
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
			// The harness may still draw the line that says why.
			if !pause() {
				return harness.RemoteStatus{State: harness.RemoteOff}
			}
			if r.unknown(n.Since(typed)) {
				return failed(harness.RemoteReasonRequest)
			}
			return failed(harness.RemoteReasonRefused)
		}
		if !pause() {
			return harness.RemoteStatus{State: harness.RemoteOff}
		}
	}
	return failed(harness.RemoteReasonTimeout)
}

// remotePause waits before an attempt looks again, and reports false once the
// attempt or the harness ended.
func (s *server) remotePause(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-s.native.Done():
		return false
	case <-time.After(remotePoll):
		return true
	}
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
	// An attempt that ended a moment ago, perhaps with a code that nobody has
	// been given yet, doesn't stand any more.
	s.mu.Lock()
	s.remote.status = harness.RemoteStatus{}
	s.mu.Unlock()
	r.Remote = &harness.RemoteStatus{State: harness.RemoteOff}
	adapter, err := adapterFor(kind)
	if err != nil || adapter.remote == nil {
		return r
	}
	ctx, stop := context.WithTimeout(context.Background(), remoteOffWait)
	defer stop()
	if adapter.remote.detach != nil {
		adapter.remote.detach(ctx)
		return r
	}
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

// What the command's menu entry says while remote control is off, while it is
// on or failed, and when Claude Code has no such command.
const (
	claudeRemoteOffered   = "Control this session from"
	claudeRemoteConnected = "Disconnect Remote Control"
	claudeRemoteUnknown   = `No commands match "` + claudeRemoteCommand + `"`
)

// Claude Code's command that makes it list its commands again, what its menu
// entry says and what it prints. It sends the model nothing.
const (
	claudeReloadCommand = "/reload-skills"
	claudeReloadOffered = "Pick up skills added or changed"
	claudeReloaded      = "Reloaded skills"
)

// What Claude Code shows after a submission about the draft Ctrl-S put aside.
// It brings a text back itself, and leaves a half-typed ! or / command.
const (
	claudeDraftRestored = "draft restored"
	claudeDraftStashed  = "draft stashed"
)

const (
	keyUp        = "\x1b[A"
	keyEnter     = "\r"
	keyStash     = "\x13" // Ctrl-S puts a draft aside, or brings it back.
	keyBackspace = "\x7f"
)

var claudeRemote = &remoteAdapter{
	signedIn:     claudeSignedIn,
	knowsAccount: claudeKnowsAccount,
	busy:         claudeRunsTurn,
	dialog:       claudeDialog,
	connect:      claudeConnect,
	disconnect:   claudeDisconnect,
	refused:      shows("/rc failed", "Remote Control requires", "Session creation failed"),
	unknown:      shows(fmt.Sprintf("Session creation failed (server %d)", harness.RemoteUnknownStatus)),
	link:         claudeRemoteLink,
}

// claudeSignedIn reports a claude.ai sign-in in Claude Code's own file.
func claudeSignedIn() bool {
	claude, _ := harness.Managed(harness.NativeClaude)
	data, _, err := readNativeFile(claudeHome, claude.SignInFile, maxSignInBytes)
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

// claudeKnowsAccount reports that Claude Code has read its account's profile,
// which it then records in .claude.json.
func claudeKnowsAccount() bool {
	data, _, err := readNativeFile(claudeHome, ".claude.json", claudePreferencesMaxBytes)
	if err != nil {
		return false
	}
	var recorded struct {
		Account struct {
			Organization string `json:"organizationUuid"`
		} `json:"oauthAccount"`
	}
	return json.Unmarshal(data, &recorded) == nil && recorded.Account.Organization != ""
}

// claudePreferencesMaxBytes bounds .claude.json, which is a few KiB here.
const claudePreferencesMaxBytes = 1 << 20

// claudeDialog reports a status record that names an open dialog.
func claudeDialog(pid int) bool {
	record, err := claudeStatusOf(claudeHome, pid)
	return err == nil && record.Status == claudeStatusWaiting
}

// claudeRunsTurn reports a status record that names a running turn.
func claudeRunsTurn(pid int) bool {
	record, err := claudeStatusOf(claudeHome, pid)
	return err == nil && record.Status == claudeStatusBusy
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

// claudeMenu reports that Claude Code's menu offers command as entry: the
// command with the entry's text beside it, and the command on the prompt that
// the menu belongs to. The text alone may be anything the agent printed.
func claudeMenu(output []byte, command, entry string) bool {
	shown := shownText(output)
	return strings.Contains(shown, shownText([]byte(command+entry))) && strings.Count(shown, command) > 1
}

// claudePaste pastes command at the prompt; claudeTakeBack deletes it.
func claudePaste(t *nativepty.Typist, command string) error {
	return t.Send("\x1b[200~" + command + "\x1b[201~")
}

func claudeTakeBack(t *nativepty.Typist, command string) error {
	return t.Send(strings.Repeat(keyBackspace, len(command)))
}

// claudeCommand puts the person's draft aside, pastes the remote-control
// command and waits for Claude Code's menu to offer it, which it does only at
// its prompt. Anything else that shows, such as a dialog, gets no Enter and
// loses what was pasted. drafted reports that there was a draft.
func claudeCommand(ctx context.Context, t *nativepty.Typist) (entry string, drafted bool, err error) {
	if err = errors.Join(t.Send(keyStash), pauseKeys(ctx)); err != nil {
		return "", false, err
	}
	// An empty prompt with nothing put aside does not change.
	if drafted, err = t.Expect(ctx, 0, anything); err != nil {
		return "", false, err
	}
	if err = claudePaste(t, claudeRemoteCommand); err != nil {
		return "", false, err
	}
	found, err := t.Expect(ctx, remoteKeyWait, func(output []byte) bool {
		for _, entry = range []string{claudeRemoteConnected, claudeRemoteOffered} {
			if claudeMenu(output, claudeRemoteCommand, entry) {
				return true
			}
		}
		entry = claudeRemoteUnknown
		return shows(entry)(output)
	})
	// A dialog may have opened since the caller looked. Enter would answer it.
	if found && err == nil && !claudeDialog(t.PID()) {
		return entry, drafted, nil
	}
	return "", false, errors.Join(err, claudeTakeBack(t, claudeRemoteCommand), errNotAtPrompt)
}

// claudeLookAgain makes Claude Code list its commands again, in place of the
// remote-control command on the prompt. It lists them as it starts, and has no
// remote control in the list when the vendor says later than that who is
// signed in. During a turn Claude Code would only queue the command, so this
// takes back what was pasted instead.
func claudeLookAgain(ctx context.Context, t *nativepty.Typist, drafted bool) error {
	if err := errors.Join(claudeTakeBack(t, claudeRemoteCommand), pauseKeys(ctx)); err != nil {
		return err
	}
	if claudeRunsTurn(t.PID()) {
		if drafted {
			return errors.Join(claudeRestore(ctx, t), errTurnRuns)
		}
		return errTurnRuns
	}
	if err := claudePaste(t, claudeReloadCommand); err != nil {
		return err
	}
	found, err := t.Expect(ctx, remoteKeyWait, func(output []byte) bool {
		return claudeMenu(output, claudeReloadCommand, claudeReloadOffered)
	})
	if !found || err != nil || claudeDialog(t.PID()) {
		return errors.Join(err, claudeTakeBack(t, claudeReloadCommand), errNotAtPrompt)
	}
	if err = t.Send(keyEnter); err != nil {
		return err
	}
	if _, err = t.Expect(ctx, remoteKeyWait, shows(claudeReloaded)); err == nil && drafted {
		err = claudeSettled(ctx, t, drafted)
	}
	return errors.Join(err, errNotOffered)
}

// claudeSettled waits after Enter until Claude Code has taken the command and
// the person's draft is back at the prompt: what they type before that is
// replaced by the draft.
func claudeSettled(ctx context.Context, t *nativepty.Typist, drafted bool) error {
	if !drafted {
		_, err := t.Expect(ctx, remoteKeyWait, shows(claudeRemoteCommand))
		return err
	}
	if shown, err := t.Expect(ctx, remoteKeyWait, shows(claudeDraftRestored, claudeDraftStashed)); err != nil || !shown {
		return err
	}
	if restored, err := t.Expect(ctx, keyPause, shows(claudeDraftRestored)); err != nil || restored {
		return err
	}
	return claudeRestore(ctx, t)
}

// claudeRestore brings back a draft that Claude Code left aside.
func claudeRestore(ctx context.Context, t *nativepty.Typist) error {
	if err := t.Send(keyStash); err != nil {
		return err
	}
	_, err := t.Expect(ctx, keyPause, anything)
	return err
}

func claudeConnect(ctx context.Context, t *nativepty.Typist) error {
	entry, drafted, err := claudeCommand(ctx, t)
	if err != nil {
		return err
	}
	switch entry {
	case claudeRemoteOffered:
		return errors.Join(t.Send(keyEnter), claudeSettled(ctx, t, drafted))
	case claudeRemoteUnknown:
		return claudeLookAgain(ctx, t, drafted)
	}
	// An earlier attempt failed: end it, so that the next try connects.
	return errors.Join(claudeEnd(ctx, t, drafted), errNotAtPrompt)
}

func claudeDisconnect(ctx context.Context, t *nativepty.Typist) error {
	entry, drafted, err := claudeCommand(ctx, t)
	if err != nil {
		return err
	}
	if entry == claudeRemoteConnected {
		return claudeEnd(ctx, t, drafted)
	}
	// Already off.
	if err = errors.Join(claudeTakeBack(t, claudeRemoteCommand), pauseKeys(ctx)); err != nil || !drafted {
		return err
	}
	return claudeRestore(ctx, t)
}

// claudeEnd submits the command while remote control is on or failed, and
// chooses "Disconnect this session" in its dialog: the first entry, where the
// last is selected. Only a connected session's dialog has the QR code entry.
func claudeEnd(ctx context.Context, t *nativepty.Typist, drafted bool) error {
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
	ups := 1
	if connected {
		ups = 2
	}
	for range ups {
		if err = t.Send(keyUp); err != nil {
			return err
		}
		// The dialog redraws its selection once it took the key.
		if _, err = t.Expect(ctx, keyPause, anything); err != nil {
			return err
		}
	}
	return errors.Join(t.Send(keyEnter), claudeSettled(ctx, t, drafted))
}

// anything accepts any output.
func anything(output []byte) bool { return len(output) != 0 }

// keyPause separates keys where nothing shows that the harness took the last:
// it takes keys that arrive together for a paste.
const keyPause = 300 * time.Millisecond

func pauseKeys(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(keyPause):
		return nil
	}
}
