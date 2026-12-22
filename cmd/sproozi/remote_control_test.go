package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const testRemoteLink = "https://claude.ai/code/session_Fixture"

// quickRemoteControl makes the bounded wait short enough for a test.
func quickRemoteControl(t *testing.T) {
	t.Helper()
	poll, wait := remoteControlPoll, remoteControlWait
	remoteControlPoll, remoteControlWait = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { remoteControlPoll, remoteControlWait = poll, wait })
}

// remoteService is a service with the running sessions ids, whose agent
// answers each request to switch on with the next of states, then the last.
func remoteService(t *testing.T, ids []string, states ...harness.RemoteStatus) (string, *[]home.Request) {
	t.Helper()
	quickRemoteControl(t)
	asked := 0
	return fakeService(t, func(q home.Request) home.Response {
		switch q.Action {
		case home.ActionSessions:
			var all []home.Status
			for _, id := range ids {
				all = append(all, home.Status{ID: id, Phase: phaseRunning, Harness: harness.NativeClaude,
					RemoteName: harness.RemoteName(harness.NativeClaude, "fixture", id, false)})
			}
			return home.Response{Sessions: append(all, home.Status{ID: remoteTestID, Phase: "retained"})}
		case home.ActionRemoteOn, home.ActionRemoteWait:
			state := states[min(asked, len(states)-1)]
			asked++
			return home.Response{RemoteControl: &state}
		case home.ActionRemoteOff, home.ActionRemoteUndo:
			return home.Response{RemoteControl: &harness.RemoteStatus{State: harness.RemoteOff}}
		}
		return home.Response{Status: &home.Status{ID: q.ID, Phase: phaseRunning, Harness: harness.NativeClaude}}
	})
}

func actions(requests []home.Request) []string {
	var out []string
	for _, r := range requests {
		out = append(out, r.Action)
	}
	return out
}

const (
	firstRunning  = "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a"
	secondRunning = "1b8d6f2f-3b2d-4c4f-9a8b-1f2e3d4c5b6a"
)

func TestRemoteWaitsForTheLinkAndReturns(t *testing.T) {
	socket, requests := remoteService(t, []string{firstRunning}, harness.RemoteStatus{State: harness.RemoteConnecting},
		harness.RemoteStatus{State: harness.RemoteOn, Link: testRemoteLink})
	// Without an ID it is the only running session.
	code, out, errOut := runCLI(cmdRemote, testSocketFlag, socket)
	if code != 0 || !strings.Contains(out, "\n  "+testRemoteLink+"\n") ||
		!strings.Contains(out, "sproozi attach 0a7c5e1e") ||
		!strings.Contains(out, "sproozi remote 0a7c5e1e --off") {
		t.Fatalf("exited %d: %q %q", code, out, errOut)
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatal("a QR code was printed where there is no terminal")
	}
	for _, r := range *requests {
		if r.Action == home.ActionRemoteOn && r.ID != firstRunning {
			t.Fatalf("another session was switched on: %+v", r)
		}
	}
	code, out, _ = runCLI(cmdRemote, firstRunning, testSocketFlag, socket, "--json")
	var view remoteControlView
	if err := json.Unmarshal([]byte(out), &view); err != nil || code != 0 || view.ID != firstRunning ||
		view.Link != testRemoteLink || view.State != harness.RemoteOn || view.Harness != harness.NativeClaude {
		t.Fatalf("--json exited %d: %s", code, out)
	}
	code, out, _ = runCLI(cmdRemote, "0a7c", testSocketFlag, socket, "--off")
	if code != 0 || !strings.Contains(out, "Remote control is off") ||
		(*requests)[len(*requests)-1].Action != home.ActionRemoteOff {
		t.Fatalf("--off exited %d: %s", code, out)
	}
}

func TestRemoteWithoutAnIDNeedsOneRunningSession(t *testing.T) {
	socket, requests := remoteService(t, []string{firstRunning, secondRunning})
	code, _, errOut := runCLI(cmdRemote, testSocketFlag, socket)
	if code != 1 || !strings.Contains(errOut, "2 sessions are running on this machine; give the ID of one") ||
		!strings.Contains(errOut, "0a7c5e1e  claude-code  fixture") || !strings.Contains(errOut, "1b8d6f2f") ||
		strings.Contains(errOut, shortID(remoteTestID)) || slices.Contains(actions(*requests), home.ActionRemoteOn) {
		t.Fatalf("several exited %d: %s", code, errOut)
	}
	socket, _ = remoteService(t, nil)
	code, _, errOut = runCLI(cmdRemote, testSocketFlag, socket)
	if code != 1 || !strings.Contains(errOut, "no session is running") || strings.Count(errOut, "sproozi ls") != 1 {
		t.Fatalf("none exited %d: %s", code, errOut)
	}
}

// Whatever keeps remote control off, the command says what to do and leaves
// the session running.
func TestRemoteSaysWhyItIsNotOn(t *testing.T) {
	reasons := map[harness.RemoteReason]string{harness.RemoteReasonHarness: "can't control remotely",
		harness.RemoteReasonCredential: "Claude Code's own sign-in",
		harness.RemoteReasonNotOffered: "administrator can turn on",
		harness.RemoteReasonImage:      "\"sproozi images prepare\"",
		harness.RemoteReasonLaunch:     "\"sproozi resume 0a7c5e1e --remote\"",
		harness.RemoteReasonTerminal:   "sproozi attach 0a7c5e1e", harness.RemoteReasonRefused: "may not include it",
		harness.RemoteReasonRequest: "so update sproozi", harness.RemoteReasonTimeout: "in time",
		harness.RemoteReasonWaiting: "refused; try again with \"sproozi remote 0a7c5e1e\""}
	cases := map[harness.RemoteStatus]string{{State: harness.RemoteConnecting}: "hasn't connected",
		{State: harness.RemoteSignIn}: "isn't signed in"}
	for reason, want := range reasons {
		state := harness.RemoteFailed
		if harness.RemoteUnoffered(reason).Validate(harness.NativeClaude) == nil {
			state = harness.RemoteUnavailable
		}
		cases[harness.RemoteStatus{State: state, Reason: reason}] = want
	}
	for status, want := range cases {
		if err := status.Validate(harness.NativeClaude); err != nil {
			t.Fatalf("%+v: %v", status, err)
		}
		socket, requests := remoteService(t, []string{firstRunning}, status)
		code, out, errOut := runCLI(cmdRemote, firstRunning, testSocketFlag, socket)
		undone := slices.Contains(actions(*requests), home.ActionRemoteUndo)
		if code != 1 || out != "" || !strings.Contains(strings.Join(strings.Fields(errOut), " "), want) ||
			undone != status.Open() || undone != strings.Contains(errOut, "Remote control is off") {
			t.Errorf("%+v exited %d: %q %q", status, code, out, errOut)
		}
		for _, action := range actions(*requests) {
			if action == home.ActionStop || action == home.ActionCancel {
				t.Errorf("%+v ended the session", status)
			}
		}
	}
}

// run and resume --remote start the session, wait for the link and return
// without a terminal; a failure says that the session still runs.
func TestRunAndResumeWithRemote(t *testing.T) {
	on := harness.RemoteStatus{State: harness.RemoteOn, Link: testRemoteLink}
	for _, args := range [][]string{{cmdRun, testutil.PrivateDir(t)}, {cmdResume, firstRunning}} {
		socket, requests := remoteService(t, []string{firstRunning}, on)
		code, out, errOut := runCLI(append(args, "--remote", testSocketFlag, socket)...)
		if code != 0 || !strings.Contains(out, testRemoteLink) || strings.Contains(errOut, "did not attach") ||
			slices.Contains(actions(*requests), home.ActionAttach) {
			t.Errorf("%v exited %d: %q %q", args, code, out, errOut)
		}
		socket, _ = remoteService(t, []string{firstRunning}, harness.RemoteStatus{State: harness.RemoteSignIn})
		code, _, errOut = runCLI(append(args, "--remote", testSocketFlag, socket)...)
		if code != 1 || !strings.Contains(errOut, "is running") || !strings.Contains(errOut, "sproozi attach ") {
			t.Errorf("%v before a sign-in exited %d: %q", args, code, errOut)
		}
	}
	for want, args := range map[string][]string{
		"leave out --json, then run": {cmdRun, "--remote", "--json"},
		"a task runs unattended":     {cmdRun, "--cluster", "--repository", "r", "--task", "x", "--remote"},
	} {
		if code, _, errOut := runCLI(args...); code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("%v exited %d: %s", args, code, errOut)
		}
	}
}

func TestRemoteOfAClusterSession(t *testing.T) {
	quickRemoteControl(t)
	view := interactiveView(phaseRunning)
	view.Harness = harness.NativeClaude
	f := serveFakeExecutor(t, view)
	answer := func(status harness.RemoteStatus) func(http.ResponseWriter) {
		data, _ := json.Marshal(status)
		return answerStatus(http.StatusOK, string(data))
	}
	on := harness.RemoteStatus{State: harness.RemoteOn, Link: testRemoteLink}
	for _, args := range [][]string{{cmdRemote, "--cluster"}, {cmdRemote, remoteTestID, "--cluster"},
		{cmdRun, "--cluster", "--repository", "sproozi", "--harness", "claude-code", "--remote"},
		{cmdResume, remoteTestID, "--cluster", "--remote"}} {
		f.reply(profile.ActionRemoteOn, answer(harness.RemoteStatus{State: harness.RemoteConnecting}))
		f.reply(profile.ActionRemoteWait, answer(on))
		code, out, errOut := runCLI(args...)
		if code != 0 || !strings.Contains(out, testRemoteLink) ||
			!strings.Contains(out, "sproozi attach "+shortID(remoteTestID)+" --cluster") {
			t.Errorf("%v exited %d: %q %q", args, code, out, errOut)
		}
	}
	if len(f.recorded("attach")) != 0 {
		t.Error("a terminal was attached")
	}
	f.reply(profile.ActionRemoteOn, answer(harness.RemoteUnoffered(harness.RemoteReasonNotOffered)))
	if code, _, errOut := runCLI(cmdRemote, remoteTestID, "--cluster"); code != 1 ||
		!strings.Contains(errOut, "this cluster doesn't offer remote control") {
		t.Errorf("not offered exited %d: %s", code, errOut)
	}
	// An address that isn't the vendor's never reaches the person.
	f.reply(profile.ActionRemoteOn, answer(harness.RemoteStatus{State: harness.RemoteOn,
		Link: "https://evil.example/code/session_a"}))
	if code, out, errOut := runCLI(cmdRemote, remoteTestID, "--cluster"); code == 0 ||
		strings.Contains(out+errOut, "evil.example") {
		t.Errorf("a foreign address exited %d: %s%s", code, out, errOut)
	}
	f.reply(profile.ActionRemoteOff, answer(harness.RemoteStatus{State: harness.RemoteOff}))
	if code, out, errOut := runCLI(cmdRemote, remoteTestID, "--cluster", "--off"); code != 0 ||
		!strings.Contains(out, "is off") {
		t.Errorf("--off exited %d: %s%s", code, out, errOut)
	}
}

// A harness that pairs phones is launched for remote control, and each command
// shows the code it was just given, with where to enter it.
func TestRemoteOfAHarnessThatPairsPhones(t *testing.T) {
	quickRemoteControl(t)
	codes := []string{"AAAA-1111", "BBBB-2222", "CCCC-3333"}
	given := 0
	socket, requests := fakeService(t, func(q home.Request) home.Response {
		if q.Action == home.ActionRemoteOn {
			given++
			return home.Response{RemoteControl: &harness.RemoteStatus{State: harness.RemoteOn, Pairing: &harness.RemotePairing{
				Code: codes[given-1], Scan: "0410", Expires: time.Now().Add(10 * time.Minute)}}}
		}
		return home.Response{Status: &home.Status{ID: q.ID, Phase: phaseRunning, Harness: harness.NativeCodex}}
	})
	for i, args := range [][]string{{cmdRun, testutil.PrivateDir(t), "--remote"}, {cmdResume, firstRunning, "--remote"},
		{cmdRemote, firstRunning}} {
		code, out, errOut := runCLI(append(args, testSocketFlag, socket)...)
		if code != 0 || !strings.Contains(out, "\n  "+codes[i]+"\n") || !strings.Contains(out, "Pair new device") ||
			!strings.Contains(out, "A paired phone shows it") || !strings.Contains(out, "expires at ") {
			t.Errorf("%v exited %d: %q %q", args, code, out, errOut)
		}
	}
	for _, r := range *requests {
		if launch := r.Action == home.ActionStart || r.Action == home.ActionResume; r.RemoteControl != launch {
			t.Errorf("%s asks for remote control: %v", r.Action, r.RemoteControl)
		}
	}
	c := controlled{id: firstRunning, kind: harness.NativeCodex, command: func(name string) string { return name }}
	on := harness.RemoteStatus{State: harness.RemoteOn}
	if text, scan := remoteOpens(c, on, time.Now()); scan != "" || !strings.Contains(text, "No pairing code came") {
		t.Errorf("without a code: %q %q", text, scan)
	}
	now := time.Now()
	on.Pairing = &harness.RemotePairing{Code: "AAAA-1111", Scan: "0410", Expires: now}
	if text, scan := remoteOpens(c, on, now); scan != "https://chatgpt.com/codex/pair?pairing_code=0410" ||
		!strings.Contains(text, "has expired") {
		t.Errorf("an expired code: %q %q", text, scan)
	}
}

// Every row of the code is as wide as the others and sets its own colors.
func TestQRCodeIsSquareAndIgnoresTheTheme(t *testing.T) {
	var out bytes.Buffer
	if err := printQR(&out, testRemoteLink); err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	// A reader needs four modules of quiet around the code.
	if strings.Contains(rows[0]+rows[1], "30") || !strings.HasPrefix(rows[2], strings.Repeat("\x1b[97;107m ", 4)) {
		t.Error("the quiet zone is too narrow")
	}
	for i, row := range rows {
		cells := strings.Count(row, ";107m") + strings.Count(row, ";40m")
		if cells < 2*len(rows)-1 || cells > 2*len(rows) || !strings.HasSuffix(row, "\x1b[0m") {
			t.Fatalf("row %d has %d cells of %d rows", i, cells, len(rows))
		}
	}
}

// unsupportedAgent is an agent that Sproozi can't control remotely.
func unsupportedAgent(t *testing.T) harness.NativeKind {
	t.Helper()
	for _, kind := range harness.ManagedKinds() {
		if harness.RemoteControlled(kind) == nil {
			return kind
		}
	}
	t.Skip("every agent has remote control")
	return ""
}

// An agent without remote control is refused before anything starts.
func TestRemoteOfAnUnsupportedAgentStartsNothing(t *testing.T) {
	const want = "so nothing was started"
	unsupported := unsupportedAgent(t)
	socket, requests := fakeService(t, func(q home.Request) home.Response {
		return home.Response{Status: &home.Status{ID: q.ID, Phase: "retained", Harness: unsupported}}
	})
	for _, args := range [][]string{{cmdRun, testutil.PrivateDir(t), "--harness", string(unsupported)},
		{cmdResume, firstRunning}} {
		code, _, errOut := runCLI(append(args, "--remote", testSocketFlag, socket)...)
		if code != 1 || !strings.Contains(strings.Join(strings.Fields(errOut), " "), want) {
			t.Errorf("%v exited %d: %s", args, code, errOut)
		}
	}
	if slices.ContainsFunc(actions(*requests), func(action string) bool { return action != home.ActionStatus }) {
		t.Errorf("the service was asked for %v", actions(*requests))
	}
	stopped := interactiveView("retained")
	stopped.Harness = unsupported
	f := serveFakeExecutor(t, stopped)
	for _, args := range [][]string{{cmdRun, "--cluster", "--repository", "r", "--harness", string(unsupported)},
		{cmdResume, remoteTestID, "--cluster"}} {
		code, _, errOut := runCLI(append(args, "--remote")...)
		if code != 1 || !strings.Contains(strings.Join(strings.Fields(errOut), " "), want) {
			t.Errorf("%v exited %d: %s", args, code, errOut)
		}
	}
	if len(f.recorded("run")) != 0 || len(f.recorded("resume")) != 0 {
		t.Error("the cluster started a session")
	}
}

// Switching off succeeds where remote control was never possible, and both
// outputs say so.
func TestRemoteOffOfAnUnavailableSessionIsOff(t *testing.T) {
	unavailable := harness.RemoteUnoffered(harness.RemoteReasonCredential)
	socket, _ := fakeService(t, func(q home.Request) home.Response {
		if q.Action == home.ActionRemoteOff {
			return home.Response{RemoteControl: &unavailable}
		}
		return home.Response{Status: &home.Status{ID: q.ID, Phase: phaseRunning, Harness: harness.NativeClaude}}
	})
	code, out, _ := runCLI(cmdRemote, firstRunning, testSocketFlag, socket, "--off", "--json")
	var view remoteControlView
	if err := json.Unmarshal([]byte(out), &view); err != nil || code != 0 ||
		view.State != harness.RemoteOff || view.Reason != "" {
		t.Fatalf("exited %d: %s", code, out)
	}
}

// A session that can't be controlled isn't offered beside one that can.
func TestRemoteChoosesAmongSessionsItCanControl(t *testing.T) {
	q := options{json: true}
	if err := q.chooseRunning(t.Context(), "here", []candidate{{firstRunning, "", unsupportedAgent(t)},
		{secondRunning, "", harness.NativeClaude}}); err != nil || q.id != secondRunning {
		t.Fatalf("chose %q: %v", q.id, err)
	}
}

// However the command ends, it says that remote control is off only once the
// gateway is known to be closed, and otherwise how to switch it off.
func TestRemoteSaysWhereAFailureLeavesIt(t *testing.T) {
	type answer struct {
		status harness.RemoteStatus
		err    error
	}
	state := func(state harness.RemoteState) answer { return answer{status: harness.RemoteStatus{State: state}} }
	lost := answer{err: errors.New("no answer")}
	foreign := answer{status: harness.RemoteStatus{State: harness.RemoteOn, Link: "https://evil.example"}}
	connecting := state(harness.RemoteConnecting)
	const switchOff = " Switch it off with \"sproozi remote --off\""
	left := map[string]answer{"Remote control is off": state(harness.RemoteOff),
		"Remote control was on already and stays on." + switchOff: state(harness.RemoteKept),
		"Remote control may still be on." + switchOff:             lost}
	for name, tc := range map[string]struct {
		on, wait  answer
		interrupt bool
		why       string
	}{
		"connecting, then stalls": {on: connecting, wait: lost, why: "no answer"},
		"fails":                   {on: lost, why: "no answer"},
		"not the vendor's address": {on: foreign,
			why: "invalid remote control status"},
		"interrupted":     {on: connecting, interrupt: true, why: "stopped waiting"},
		"never connects":  {on: connecting, wait: connecting, why: "hasn't connected"},
		"isn't signed in": {on: state(harness.RemoteSignIn), why: "isn't signed in"},
	} {
		for want, undo := range left {
			for _, asJSON := range []bool{false, true} {
				quickRemoteControl(t)
				ctx, leave := context.WithCancel(t.Context())
				var out bytes.Buffer
				q := &options{cmd: command{name: cmdRemote}, json: asJSON, out: &out}
				undone := 0
				err := q.controlRemotely(ctx, controlled{id: firstRunning, kind: harness.NativeClaude,
					command: func(name string) string { return "sproozi " + name },
					request: func(ctx context.Context, order session.RemoteOrder) (harness.RemoteStatus, error) {
						switch order {
						case session.RemoteSwitchOn:
							if tc.interrupt {
								leave()
							}
							return tc.on.status, tc.on.err
						case session.RemoteWait:
							return tc.wait.status, tc.wait.err
						}
						if undone++; order != session.RemoteUndo || ctx.Err() != nil {
							t.Errorf("%s: asked for %s, %v", name, order, ctx.Err())
						}
						return undo.status, undo.err
					}})
				leave()
				if err == nil || !strings.Contains(err.Error(), tc.why) ||
					!strings.HasSuffix(err.Error(), ". "+want) || undone != 1 {
					t.Errorf("%s: undone %d times: %v, want %q", name, undone, err, want)
				}
				open := undo.status.State != harness.RemoteOff
				if out.Len() > 0 && strings.Contains(out.String(), "remoteOn") != open {
					t.Errorf("%s: %s, want open %v", name, out.String(), open)
				}
				shown := asJSON && tc.on.err == nil && tc.wait.err == nil && !tc.interrupt && tc.on != foreign
				if shown != (out.Len() > 0) {
					t.Errorf("%s: printed %q", name, out.String())
				}
			}
		}
	}
}

// Ctrl-C doesn't end switching off, and a failure says that it may still be on,
// unless the session doesn't run.
func TestSwitchingOffSaysOnlyWhatIsKnown(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	leave()
	var failure error
	c := controlled{id: firstRunning, kind: harness.NativeClaude,
		command: func(name string) string { return "sproozi " + name },
		request: func(ctx context.Context, _ session.RemoteOrder) (harness.RemoteStatus, error) {
			return harness.RemoteStatus{State: harness.RemoteOff}, errors.Join(ctx.Err(), failure)
		}}
	var out bytes.Buffer
	q := &options{cmd: command{name: cmdRemote}, off: true, out: &out}
	if err := q.controlRemotely(ctx, c); err != nil || !strings.Contains(out.String(), "Remote control is off") {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	failure = errors.New("no answer")
	if err := q.controlRemotely(ctx, c); err == nil || out.Len() != 0 ||
		!strings.Contains(err.Error(), "may still be on") {
		t.Fatalf("%q %v", out.String(), err)
	}
	c.ended = true
	if err := q.controlRemotely(ctx, c); err == nil || strings.Contains(err.Error(), "may still be on") {
		t.Fatal(err)
	}
}

// A service from before remote control refuses the requests. The command says how
// to update it, and doesn't claim that remote control may be on.
func TestRemoteWithAnOlderServiceSaysToUpdateIt(t *testing.T) {
	socket, requests := fakeService(t, func(q home.Request) home.Response {
		if q.Action == home.ActionStatus {
			return home.Response{Status: &home.Status{ID: q.ID, Phase: phaseRunning, Harness: harness.NativeClaude}}
		}
		return home.Response{Error: "home: invalid control request", Rejected: true}
	})
	for _, args := range [][]string{{cmdRemote, firstRunning}, {cmdRemote, firstRunning, "--off"},
		{cmdRun, testutil.PrivateDir(t), "--remote"}, {cmdResume, firstRunning, "--remote"}} {
		code, out, errOut := runCLI(append(args, testSocketFlag, socket)...)
		said := strings.Join(strings.Fields(errOut), " ")
		if code != 1 || out != "" || !strings.Contains(said, "sproozi service stop") ||
			!strings.Contains(said, startServiceCommand) ||
			strings.Contains(said, "may still be on") || slices.Contains(actions(*requests), home.ActionRemoteUndo) {
			t.Errorf("%v exited %d: %q %q", args, code, out, errOut)
		}
	}
}

// An open remote control shows wherever a person looks at their sessions.
func TestStatusAndListShowRemoteControl(t *testing.T) {
	off := home.Status{ID: secondRunning, Phase: phaseRunning, Harness: harness.NativeClaude}
	on := home.Status{ID: firstRunning, Phase: phaseRunning, Harness: harness.NativeClaude, RemoteOn: true}
	listed := []home.Status{off}
	socket, _ := fakeService(t, func(q home.Request) home.Response {
		if q.Action == home.ActionSessions {
			return home.Response{Sessions: listed}
		}
		return home.Response{Status: &listed[len(listed)-1]}
	})
	if _, out, _ := runCLI(cmdSessions, testSocketFlag, socket); strings.Contains(out, "REMOTE") {
		t.Errorf("with none on:\n%s", out)
	}
	listed = append(listed, on)
	_, out, errOut := runCLI(cmdSessions, testSocketFlag, socket)
	for row := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		want := map[bool]string{true: "on", false: "-"}[strings.HasPrefix(row, shortID(firstRunning))]
		if strings.HasPrefix(row, "ID") {
			want = "REMOTE"
		}
		if fields := strings.Fields(row); !slices.Contains(fields, want) || want != "-" && fields[len(fields)-1] != want {
			t.Errorf("row %q %s", row, errOut)
		}
	}
	_, out, _ = runCLI(cmdStatus, firstRunning, testSocketFlag, socket)
	if !strings.Contains(out, "sproozi remote 0a7c5e1e --off") {
		t.Errorf("status:\n%s", out)
	}
	view := interactiveView(phaseRunning)
	view.RemoteOn = true
	serveFakeExecutor(t, view)
	_, out, errOut = runCLI(cmdStatus, remoteTestID, "--cluster")
	if !strings.Contains(out, "sproozi remote "+shortID(remoteTestID)+" --cluster --off") {
		t.Errorf("status in a cluster:\n%s%s", out, errOut)
	}
}

// Whoever switches remote control off wins over a command that still waits for
// it: that one asks once to switch it on, then only whether it is on.
func TestSwitchingOffEndsACommandThatWaits(t *testing.T) {
	off := harness.RemoteStatus{State: harness.RemoteOff, Reason: harness.RemoteReasonSwitchedOff}
	for name, states := range map[string][]harness.RemoteStatus{
		"while it waits":     {{State: harness.RemoteConnecting}, {State: harness.RemoteConnecting}, off},
		"during its request": {off},
	} {
		t.Run(name, func(t *testing.T) {
			socket, requests := remoteService(t, []string{firstRunning}, states...)
			code, out, errOut := runCLI(cmdRemote, firstRunning, testSocketFlag, socket)
			if code != 1 || strings.Contains(out, "is on") ||
				!strings.Contains(strings.Join(strings.Fields(errOut), " "), "was switched off while this command waited for it") ||
				!strings.Contains(errOut, "sproozi remote 0a7c5e1e") {
				t.Fatalf("exited %d: %q %q", code, out, errOut)
			}
			asked := slices.DeleteFunc(actions(*requests), func(a string) bool { return !strings.HasPrefix(a, "remote-") })
			want := append([]string{home.ActionRemoteOn}, slices.Repeat([]string{home.ActionRemoteWait}, len(states)-1)...)
			if !slices.Equal(asked, want) {
				t.Fatalf("asked %q, want %q", asked, want)
			}
		})
	}
}

// The warning comes once, before the gateway may serve remote control.
func TestRemoteWarnsBeforeTheGatewayOpens(t *testing.T) {
	for name, status := range map[string]harness.RemoteStatus{
		"on":          {State: harness.RemoteOn, Link: testRemoteLink},
		"sign-in":     {State: harness.RemoteSignIn},
		"connecting":  {State: harness.RemoteConnecting},
		"refused":     {State: harness.RemoteFailed, Reason: harness.RemoteReasonRefused},
		"unavailable": harness.RemoteUnoffered(harness.RemoteReasonLaunch),
	} {
		for _, asJSON := range []bool{false, true} {
			socket, _ := remoteService(t, []string{firstRunning}, status)
			args := []string{cmdRemote, firstRunning, testSocketFlag, socket}
			if asJSON {
				args = append(args, "--json")
			}
			if errOut := captureStderr(t, func() { runCLI(args...) }); strings.Count(errOut, remoteWarning) != 1 {
				t.Errorf("%s, --json %v: %q", name, asJSON, errOut)
			}
		}
	}
}
