package harness

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
		if got := RemoteName(NativeClaude, repository, id, false); got != want || !ValidRemoteName(got) {
			t.Errorf("%q: %q, want %q (valid %v)", repository, got, want, ValidRemoteName(got))
		}
	}
	for _, kind := range ManagedKinds() {
		remote := RemoteControlled(kind)
		for _, asked := range []bool{false, true} {
			want := remote != nil && (asked || !remote.AtLaunch)
			if got := RemoteName(kind, "sproozi", id, asked); (got != "") != want {
				t.Errorf("%s, asked %v, is named %q", kind, asked, got)
			}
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

// The code is typed into the vendor's app, so only its exact form is shown,
// and it pairs a phone, so no log line holds it.
func TestRemoteStatusAcceptsOnlyTheVendorsPairingCode(t *testing.T) {
	expires := time.Now().Add(time.Minute)
	with := func(code string, expires time.Time) RemoteStatus {
		return RemoteStatus{State: RemoteOn, Pairing: &RemotePairing{Code: code, Expires: expires}}
	}
	valid := with("N2FD-6VRU", expires)
	scanned := with("N2FD-6VRU", expires)
	scanned.Pairing.Scan = "0410241130-_aZ"
	form := RemoteControlled(NativeCodex).Pairing
	if got := form.ScanAddress(scanned.Pairing); got != "https://chatgpt.com/codex/pair?pairing_code=0410241130-_aZ" {
		t.Errorf("a phone scans %q", got)
	}
	for _, scan := range []string{"https://evil.test/", "1&x=2", "1#", "1\n", "a%20", strings.Repeat("1", 257)} {
		status := with("N2FD-6VRU", expires)
		status.Pairing.Scan = scan
		if status.Validate(NativeCodex) == nil || form.ScanAddress(status.Pairing) != "" {
			t.Errorf("%q is accepted to scan", scan)
		}
	}
	for _, status := range []RemoteStatus{valid, scanned, {State: RemoteOn}} {
		if err := status.Validate(NativeCodex); err != nil {
			t.Errorf("%+v: %v", status, err)
		}
	}
	for _, code := range []string{"", "n2fd-6vru", "N2FD-6VRU\n", "N2FD6VRU", "N2FD-6VRU-X", "\x1b[2JAAAA-BBBB", "AAAA BBBB"} {
		if with(code, expires).Validate(NativeCodex) == nil {
			t.Errorf("%q is accepted", code)
		}
	}
	linked, connecting := valid, valid
	linked.Link, connecting.State = "https://claude.ai/code/session_a1B2", RemoteConnecting
	for name, status := range map[string]RemoteStatus{"no expiry": with("N2FD-6VRU", time.Time{}), "a link": linked,
		"not on": connecting} {
		if status.Validate(NativeCodex) == nil {
			t.Errorf("a code with %s is accepted", name)
		}
	}
	if valid.Validate(NativeClaude) == nil {
		t.Error("a code for a harness that opens a link is accepted")
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if text := fmt.Sprintf(verb, *valid.Pairing) + fmt.Sprintf(verb, valid); strings.Contains(text, "6VRU") {
			t.Errorf("%s prints the code: %s", verb, text)
		}
	}
}

func TestRemoteHostnameIsAnAddressLabelForALaunchedHarness(t *testing.T) {
	label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	for repository, want := range map[string]string{"sproozi": "sproozi-0a7c5e1e", "My_Repo.git": "my-repo-git-0a7c5e1e",
		"": "sproozi-0a7c5e1e", strings.Repeat("a", 90): strings.Repeat("a", 31) + "-0a7c5e1e",
		strings.Repeat("a", 30) + "-b": strings.Repeat("a", 30) + "-0a7c5e1e"} {
		name := RemoteName(NativeCodex, repository, "0a7c5e1e-3b2d-4c4f-9a8b-1f2e3d4c5b6a", true)
		if got := RemoteHostname(NativeCodex, name); got != want || !label.MatchString(got) {
			t.Errorf("%q: %q, want %q", repository, got, want)
		}
		if got := RemoteHostname(NativeClaude, name); got != "" {
			t.Errorf("a harness that takes its name at launch changes the host name to %q", got)
		}
	}
	if got := RemoteHostname(NativeCodex, ""); got != "" {
		t.Errorf("a launch without remote control has host name %q", got)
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

// The gateway, which the caller opened, stays open only for a harness that is
// connected or connecting.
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
		{name: "on", on: true, reply: `{"op":"remote-on","state":"active","remote":{"state":"sign-in"}}`, want: "remote-on"},
		{name: "unavailable", on: true, want: "remote-on close",
			reply: `{"op":"remote-on","state":"active","remote":{"state":"unavailable","reason":"credential"}}`},
		{name: "failed", on: true, want: "remote-on close",
			reply: `{"op":"remote-on","state":"active","remote":{"state":"failed","reason":"refused"}}`},
		{name: "no answer", on: true, err: errors.New("lost"), want: "remote-on close", fails: true},
		{name: "an older image", on: true, err: errors.New("exit status 1: unknown native session operation"),
			want: "remote-on close"},
		{name: "off", want: "remote-off close"},
		{name: "off without an answer", err: errors.New("lost"), want: "remote-off close"},
	} {
		steps = nil
		_, err := SwitchRemote(t.Context(), NativeClaude, tc.on, gate, answer(tc.reply, tc.err))
		if got := strings.Join(steps, " "); got != tc.want || (err != nil) != tc.fails {
			t.Errorf("%s: %s, %v", tc.name, got, err)
		}
	}
}

// Neither a sandbox that stalls nor a caller that has gone keeps the gateway
// open.
func TestSwitchingOffClosesTheGatewayRegardless(t *testing.T) {
	wait := remoteOnWait
	remoteOnWait = 100 * time.Millisecond
	t.Cleanup(func() { remoteOnWait = wait })
	stalled := func(ctx context.Context, _ NativeOp) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		on  bool
	}{
		"off, stalled": {t.Context(), false}, "off, caller gone": {gone, false}, "on, caller gone": {gone, true},
		"on, stalled": {t.Context(), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			closed, begun := false, time.Now()
			gate := func(ctx context.Context, on bool) error {
				if on {
					return nil
				}
				closed = ctx.Err() == nil
				return ctx.Err()
			}
			_, _ = SwitchRemote(tc.ctx, NativeClaude, tc.on, gate, stalled)
			if took := time.Since(begun); !closed || took > 5*time.Second {
				t.Errorf("closed %v after %s", closed, took)
			}
		})
	}
}
