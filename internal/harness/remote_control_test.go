package harness

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRemoteNameIsRecognisableAndSafe(t *testing.T) {
	const id = "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a"
	for repository, want := range map[string]string{
		"sproozi": "sproozi 0a7c5e1e", "my repo.git": "my-repo.git 0a7c5e1e", "": "sproozi 0a7c5e1e",
		"--name": "name 0a7c5e1e", "\x1b[31m\u00e9": "sproozi 0a7c5e1e", "..": "sproozi 0a7c5e1e",
		strings.Repeat("a", 90): strings.Repeat("a", 64) + " 0a7c5e1e",
	} {
		if repository == "\x1b[31m\u00e9" {
			want = "31m- 0a7c5e1e"
		}
		if got := RemoteName(repository, id); got != want || !ValidRemoteName(got) {
			t.Errorf("%q: %q, want %q (valid %v)", repository, got, want, ValidRemoteName(got))
		}
	}
	for _, name := range []string{"", "x", "a\nb 0a7c5e1e", "-x 0a7c5e1e"} {
		if ValidRemoteName(name) {
			t.Errorf("%q is accepted", name)
		}
	}
}

// The sandbox writes the status, and its link is printed for a person to open.
func TestRemoteStatusAcceptsOnlyTheVendorsAddress(t *testing.T) {
	for _, link := range []string{"", "http://claude.ai/code/session_a", "https://claude.ai.evil/code/session_a",
		"https://claude.ai/code/session_a?x=1", "https://claude.ai/code/session_a\x1b[2J", "https://claude.ai/oauth/session_a",
		"https://user@claude.ai/code/session_a"} {
		if (RemoteStatus{State: RemoteOn, Link: link}).Validate(NativeClaude) == nil {
			t.Errorf("%q is accepted", link)
		}
	}
	valid := RemoteStatus{State: RemoteOn, Link: "https://claude.ai/code/session_a1B2"}
	if err := valid.Validate(NativeClaude); err != nil {
		t.Error(err)
	}
	if valid.Validate(NativeCodex) == nil {
		t.Error("a link for a harness without remote control is accepted")
	}
	for _, status := range []RemoteStatus{{}, {State: "other"}, {State: RemoteFailed}, {State: RemoteUnavailable},
		{State: RemoteFailed, Reason: "text from the sandbox"}, {State: RemoteConnecting, Link: valid.Link}} {
		if status.Validate(NativeClaude) == nil {
			t.Errorf("%+v is accepted", status)
		}
	}
}

func TestRemoteControlIsOnlyForASignedInInteractiveLaunch(t *testing.T) {
	for _, tc := range []struct {
		launch  NativeLaunch
		offered bool
	}{
		{NativeLaunch{Harness: NativeClaude, SignInDirectory: "/login"}, true},
		{NativeLaunch{Harness: NativeClaude}, false},
		{NativeLaunch{Harness: NativeClaude, SignInDirectory: "/login", Task: "x"}, false},
		{NativeLaunch{Harness: NativeCodex, SignInDirectory: "/login"}, RemoteControlled(NativeCodex) != nil},
		{NativeLaunch{Harness: NativeCopilot, SignInDirectory: "/login"}, RemoteControlled(NativeCopilot) != nil},
	} {
		l := tc.launch
		l.OfferRemote("repository 0a7c5e1e")
		if (l.RemoteName != "") != tc.offered {
			t.Errorf("%+v: offered %v", tc.launch, l.RemoteName != "")
		}
	}
}

// The gateway opens before the harness connects and closes whatever the
// harness answers.
func TestSwitchRemoteOrdersTheGatewayAndTheHarness(t *testing.T) {
	var steps []string
	gate := func(_ context.Context, on bool) error {
		steps = append(steps, map[bool]string{true: "open", false: "close"}[on])
		return nil
	}
	answer := func(reply string, err error) NativeControl {
		return func(_ context.Context, op NativeOp) ([]byte, error) {
			steps = append(steps, string(op))
			return []byte(reply), err
		}
	}
	for _, tc := range []struct {
		name, reply, want string
		on, fails         bool
		err               error
	}{
		{name: "on", on: true, reply: `{"op":"remote-on","state":"active","remote":{"state":"sign-in"}}`, want: "open remote-on"},
		{name: "unavailable", on: true, want: "open remote-on close",
			reply: `{"op":"remote-on","state":"active","remote":{"state":"unavailable","reason":"credential"}}`},
		{name: "no answer", on: true, err: errors.New("lost"), want: "open remote-on close", fails: true},
		{name: "off", want: "remote-off close"},
		{name: "off without an answer", err: errors.New("lost"), want: "remote-off close"},
	} {
		steps = nil
		_, err := SwitchRemote(t.Context(), NativeClaude, tc.on, gate, answer(tc.reply, tc.err))
		if got := strings.Join(steps, " "); got != tc.want || (err != nil) != tc.fails {
			t.Errorf("%s: %s, %v", tc.name, got, err)
		}
	}
	// A client that asks again must not wait longer than a request may take.
	if remoteOffWait >= 45*time.Second {
		t.Errorf("switching off may take %s", remoteOffWait)
	}
}
