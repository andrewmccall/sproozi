package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
	"golang.org/x/term"
	"rsc.io/qr"
)

// This file switches a running session's remote control, its vendor's own way
// to follow and prompt it from a phone or browser (ADR 0098).

// remoteControlPoll is how often the command asks whether the agent has
// connected, and remoteControlWait how long it does.
var (
	remoteControlPoll = time.Second
	remoteControlWait = time.Minute
)

// controlled is a running session whose remote control this command switches.
type controlled struct {
	id   string
	kind harness.NativeKind
	// request asks the service or the cluster's executor.
	request func(ctx context.Context, on bool) (harness.RemoteStatus, error)
	// attach connects the terminal, for a sign-in.
	attach func(ctx context.Context) error
	// command is another command for this session, for what to do next.
	command func(name string) string
}

// remoteControlView is what --json prints.
type remoteControlView struct {
	ID      string             `json:"id"`
	Harness harness.NativeKind `json:"harness"`
	harness.RemoteStatus
}

// localControlled is this machine's session q.id.
func (q *options) localControlled(kind harness.NativeKind) controlled {
	return controlled{id: q.id, kind: kind,
		request: func(ctx context.Context, on bool) (harness.RemoteStatus, error) {
			action := home.ActionRemoteOff
			if on {
				action = home.ActionRemoteOn
			}
			response, err := home.Call(ctx, q.socket, home.Request{Action: action, ID: q.id})
			if err != nil {
				return harness.RemoteStatus{}, q.homeError(err)
			}
			if response.RemoteControl == nil {
				return harness.RemoteStatus{}, errors.New("the service sent no remote control status")
			}
			return *response.RemoteControl, nil
		},
		attach:  func(ctx context.Context) error { return q.homeError(attach(ctx, q.socket, q.id, q.allowClipboard)) },
		command: func(name string) string { return fmt.Sprintf("sproozi %s %s", name, shortID(q.id)) }}
}

// clusterControlled is the cluster's session q.id.
func (q *options) clusterControlled(target remoteTarget, kind harness.NativeKind) controlled {
	return controlled{id: q.id, kind: kind,
		request: func(ctx context.Context, on bool) (harness.RemoteStatus, error) {
			status, err := target.Client.Remote(ctx, q.id, on)
			if err != nil {
				err = q.remoteActionError(ctx, target, q.id, cmdRemote, err)
			}
			return status, err
		},
		attach:  func(ctx context.Context) error { return q.attachRemote(ctx, target, q.id) },
		command: func(name string) string { return q.remoteCommand(name, q.id) }}
}

// controlRemotely switches c's remote control on and shows its link, or off.
// It never ends the session.
func (q *options) controlRemotely(ctx context.Context, c controlled) error {
	if q.off {
		// It is off even where it was never possible, whatever the answer says.
		if _, err := c.request(ctx, false); err != nil {
			return err
		}
		if q.json {
			return writeJSON(q.out, remoteControlView{c.id, c.kind, harness.RemoteStatus{State: harness.RemoteOff}})
		}
		_, err := fmt.Fprintf(q.plain(), "Remote control is off for session %s, which keeps running.\n", c.id)
		return err
	}
	status, err := connected(ctx, c)
	if err != nil {
		return q.stillRunning(c, err)
	}
	if status.State == harness.RemoteSignIn && !q.json && !q.detach && q.interactive() {
		_, _ = fmt.Fprintf(plainStderr(), "%s isn't signed in in this session yet. Opening its terminal: %s. "+
			"Remote control comes on by itself after that. Then press Ctrl-] to leave the terminal and see how to open it; "+
			"the session keeps running.\n", harness.NativeDisplayName(c.kind), harness.RemoteControlled(c.kind).SignIn)
		if err = c.attach(ctx); err != nil {
			return err
		}
		if status, err = connected(ctx, c); err != nil {
			return q.stillRunning(c, err)
		}
	}
	if q.json {
		if err = writeJSON(q.out, remoteControlView{c.id, c.kind, status}); err != nil {
			return err
		}
	}
	if problem := remoteProblem(c, status); problem != "" {
		return errors.New(problem)
	}
	if q.json {
		return nil
	}
	text, scan := remoteOpens(c, status, time.Now())
	if _, err = fmt.Fprint(q.plain(), text); err != nil {
		return err
	}
	if out, ok := q.out.(*os.File); ok && scan != "" && term.IsTerminal(int(out.Fd())) {
		if err = printQR(out, scan); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(q.plain(), "Open its terminal with: %s    Switch remote control off with: %s --off\n",
		c.command(cmdAttach), c.command(cmdRemote))
	return err
}

// remoteOpens says how the person opens c, which is on, from their phone, and
// returns the address that a QR code holds, if any.
func remoteOpens(c controlled, status harness.RemoteStatus, now time.Time) (text, scan string) {
	remote := harness.RemoteControlled(c.kind)
	text = fmt.Sprintf("Remote control is on for session %s. ", c.id)
	if status.Link != "" {
		return text + fmt.Sprintf("Open it in %s:\n  %s\n", remote.App, status.Link), status.Link
	}
	text += fmt.Sprintf("A paired phone shows it in %s.\n", remote.App)
	if status.Pairing == nil {
		return text + fmt.Sprintf("No pairing code came for another phone; for one, try again with \"%s\".\n",
			c.command(cmdRemote)), ""
	}
	expires := "has expired"
	if left := status.Pairing.Expires.Sub(now); left > 0 {
		expires = fmt.Sprintf("expires at %s", status.Pairing.Expires.Local().Format("15:04"))
	}
	scan = remote.Pairing.ScanAddress(status.Pairing)
	enter := "enter this code"
	if scan != "" {
		enter = "scan the QR code or enter this code"
	}
	return text + fmt.Sprintf("To pair another phone, %s, and %s, which %s:\n  %s\n", remote.Pairing.Steps, enter, expires,
		status.Pairing.Code), scan
}

// refuseRemote refuses run and resume --remote before anything starts for an
// agent that Sproozi can't control remotely.
func (q *options) refuseRemote(kind harness.NativeKind) error {
	if !q.remote || harness.RemoteControlled(kind) != nil {
		return nil
	}
	return fmt.Errorf("sproozi can't control %s remotely, so nothing was started; leave out --remote",
		harness.NativeDisplayName(kind))
}

// connected switches remote control on and waits until it is, can't be, or
// needs a sign-in.
func connected(ctx context.Context, c controlled) (harness.RemoteStatus, error) {
	noticed := false
	for until := time.Now().Add(remoteControlWait); ; {
		status, err := c.request(ctx, true)
		if err == nil {
			// The link comes from the sandbox: only the vendor's own is shown.
			err = status.Validate(c.kind)
		}
		if err != nil || status.Settled() || time.Now().After(until) {
			return status, err
		}
		if !noticed {
			noticed = true
			_, _ = fmt.Fprintf(plainStderr(), "Switching on remote control for session %s\n", shortID(c.id))
		}
		select {
		case <-ctx.Done():
			return status, errors.New("stopped waiting for remote control")
		case <-time.After(remoteControlPoll):
		}
	}
}

// stillRunning adds to a failure what a run or resume must not leave unsaid.
func (q *options) stillRunning(c controlled, err error) error {
	if q.action() == cmdRemote {
		return err
	}
	return fmt.Errorf("%w; session %s is running: try again with \"%s\"", err, c.id, c.command(cmdRemote))
}

// remoteProblem says why remote control isn't on and what to do, or nothing
// when it is.
func remoteProblem(c controlled, status harness.RemoteStatus) string {
	name, retry := harness.NativeDisplayName(c.kind), fmt.Sprintf("try again with \"%s\"", c.command(cmdRemote))
	look := fmt.Sprintf("look at its terminal with \"%s\", then %s", c.command(cmdAttach), retry)
	switch status.State {
	case harness.RemoteOn:
		return ""
	case harness.RemoteSignIn:
		return fmt.Sprintf("session %s is running, but %s isn't signed in in it, so remote control isn't on yet; "+
			"run \"%s\" in a terminal and %s: remote control comes on by itself, and \"%s\" shows how to open it", c.id, name,
			c.command(cmdAttach), harness.RemoteControlled(c.kind).SignIn, c.command(cmdRemote))
	case harness.RemoteConnecting:
		return fmt.Sprintf("session %s is running, but %s hasn't connected remote control yet. It may be waiting for "+
			"an answer in its terminal: %s", c.id, name, look)
	}
	switch status.Reason {
	case harness.RemoteReasonHarness:
		return fmt.Sprintf("session %s runs %s, which sproozi can't control remotely; use its terminal with \"%s\"",
			c.id, name, c.command(cmdAttach))
	case harness.RemoteReasonCredential:
		return fmt.Sprintf("session %s uses a key or token the gateway holds, and remote control needs %s's own "+
			"sign-in; set that up with \"sproozi init --harness %s --sign-in\", or in a cluster ask its "+
			"administrator, then start a new session", c.id, name, c.kind)
	case harness.RemoteReasonNotOffered:
		return "this cluster doesn't offer remote control; its administrator can turn on remoteControl in the " +
			"executor's configuration (docs/reference/cluster-executors.md)"
	case harness.RemoteReasonLaunch:
		return fmt.Sprintf("session %s started without remote control; stop it with \"%s\" and continue it with "+
			"\"%s --remote\"", c.id, c.command(cmdStop), c.command(cmdResume))
	case harness.RemoteReasonTerminal:
		return fmt.Sprintf("session %s is running, but its terminal wasn't at %s's prompt, so remote control isn't "+
			"on; %s", c.id, name, look)
	case harness.RemoteReasonRefused:
		return fmt.Sprintf("session %s is running, but %s couldn't connect remote control. Its account may not "+
			"include it, or may have it turned off: %s", c.id, name, look)
	}
	if status.Reason == harness.RemoteReasonWaiting {
		return fmt.Sprintf("session %s is running, but remote control isn't on: %s was waiting to try again after "+
			"attempts that were refused; %s", c.id, name, retry)
	}
	if status.Reason == harness.RemoteReasonRequest {
		return fmt.Sprintf("session %s is running, but remote control isn't on: the request that %s made "+
			"for it wasn't accepted. %s or its vendor's service may have changed, so update sproozi; then stop and "+
			"resume the session, and %s", c.id, name, name, retry)
	}
	return fmt.Sprintf("session %s is running, but %s didn't connect remote control in time; %s", c.id, name, look)
}

// candidate is a running session that a command without an ID may mean.
type candidate struct {
	id, repository string
	kind           harness.NativeKind
}

// chooseRunning sets q.id to the only running session, or asks which.
func (q *options) chooseRunning(ctx context.Context, where string, running []candidate) error {
	// A session that can't be controlled is no choice beside one that can.
	if able := slices.DeleteFunc(slices.Clone(running), func(c candidate) bool {
		return harness.RemoteControlled(c.kind) == nil
	}); len(able) != 0 {
		running = able
	}
	switch len(running) {
	case 0:
		return fmt.Errorf("no session is running %s; start one with \"sproozi run --remote\", or see \"%s\"", where,
			q.listCommand())
	case 1:
		q.id = running[0].id
		return nil
	}
	var list strings.Builder
	for i, c := range running {
		row := fmt.Sprintf("  %d) %s  %s  %s", i+1, shortID(c.id), c.kind, c.repository)
		_, _ = fmt.Fprintln(&list, strings.TrimRight(row, " "))
	}
	if q.json || !q.interactive() {
		return fmt.Errorf("%d sessions are running %s; give the ID of one:\n%s", len(running), where,
			strings.TrimRight(list.String(), "\n"))
	}
	_, _ = fmt.Fprintf(plainStderr(), "Several sessions are running %s:\n%sWhich one? [1-%d] ", where, &list, len(running))
	answer, err := interruptible(ctx, func() (string, error) { return bufio.NewReader(os.Stdin).ReadString('\n') })
	if err != nil {
		_, _ = fmt.Fprintln(plainStderr())
	}
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > len(running) {
		return errors.New("no session was chosen")
	}
	q.id = running[n-1].id
	return nil
}

// chooseLocal completes a missing session ID from this machine's sessions.
func (q *options) chooseLocal(ctx context.Context) error {
	if q.id != "" {
		return nil
	}
	response, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionSessions})
	if err != nil {
		return q.homeError(err)
	}
	var running []candidate
	for _, s := range response.Sessions {
		if s.Phase == phaseRunning {
			running = append(running, candidate{s.ID, repositoryOf(s), s.Harness})
		}
	}
	if err = q.chooseRunning(ctx, "on this machine", running); err != nil && len(running) == 0 {
		return fmt.Errorf("%w (%s)", err, clusterSessionHint)
	}
	return err
}

// repositoryOf is the repository in the name that a local session has in its
// vendor's list, or empty.
func repositoryOf(s home.Status) string {
	repository, _, _ := strings.Cut(s.RemoteName, " ")
	return repository
}

// runningIn are the cluster's running interactive sessions.
func runningIn(views []work.View) []candidate {
	var running []candidate
	for _, v := range views {
		if v.Mode == work.ModeInteractive && string(v.Phase) == phaseRunning {
			running = append(running, candidate{v.ID, v.Repository, v.Harness})
		}
	}
	return running
}

// printQR draws link as a QR code of half-height blocks. It sets its own
// colors, dark on light, so a camera reads it whatever the terminal's theme.
func printQR(w io.Writer, link string) error {
	code, err := qr.Encode(link, qr.L)
	if err != nil {
		return err
	}
	// The quiet zone a reader needs around the code.
	const margin = 4
	var b strings.Builder
	for y := -margin; y < code.Size+margin; y += 2 {
		for x := -margin; x < code.Size+margin; x++ {
			b.WriteString(map[[2]bool]string{
				{false, false}: "\x1b[97;107m ", {true, true}: "\x1b[30;40m ",
				{true, false}: "\x1b[30;107m▀", {false, true}: "\x1b[30;107m▄",
			}[[2]bool{code.Black(x, y), code.Black(x, y+1)}])
		}
		b.WriteString("\x1b[0m\n")
	}
	_, err = io.WriteString(w, b.String())
	return err
}
