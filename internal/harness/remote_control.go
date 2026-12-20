package harness

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Remote control is a vendor's own way to follow and prompt a running session
// from its phone or web app. The person switches it on per session and the
// gateway serves its requests only for that session (ADR 0098).

// RemoteControl is how a harness's vendor offers it.
type RemoteControl struct {
	// App is where the person opens the session, such as "the Claude app or
	// claude.ai/code".
	App string
	// SignIn is what the person does in the harness's terminal to sign in.
	SignIn string
	// Link is the exact form of the vendor's address for a session, for a
	// vendor that opens a session by its address. The sandbox reports the
	// address, so one of any other form is refused.
	Link *regexp.Regexp
	// Pairing is how the person's phone is paired, for a vendor that pairs
	// devices instead. A harness has a Link or a Pairing.
	Pairing *RemotePairingForm
	// AtLaunch: the harness can be controlled only when it was launched for
	// it, so a person asks for it as they start or resume the session.
	AtLaunch bool
}

// RemotePairingForm is how a vendor pairs a phone with a session by a code.
type RemotePairingForm struct {
	// Code is the exact form of the code a person types. The sandbox reports
	// it, so one of any other form is refused.
	Code *regexp.Regexp
	// Scan is the exact form of the code a phone scans.
	Scan *regexp.Regexp
	// Address is the vendor's address that Scan's code ends, as the vendor's
	// own QR code holds it. The sandbox reports only the code.
	Address string
	// Steps is where the person enters or scans the code, such as "in the
	// ChatGPT app, open Codex, then Settings".
	Steps string
}

// ScanAddress is the address a phone scans to pair, or empty without a code.
func (f *RemotePairingForm) ScanAddress(p *RemotePairing) string {
	if p == nil || !f.Scan.MatchString(p.Scan) {
		return ""
	}
	return f.Address + p.Scan
}

// codexPairingCode is the form of the manual code Codex 0.178.0 was recorded
// receiving, such as N2FD-6VRU.
var codexPairingCode = regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)

// codexPairingScan is the form of the long code it receives beside it, which
// the ChatGPT desktop app 26.1106 draws at the end of codexPairingAddress.
var codexPairingScan = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

const codexPairingAddress = "https://chatgpt.com/codex/pair?pairing_code="

// claudeRemoteLink is claude.ai's address of a remote-control session.
var claudeRemoteLink = regexp.MustCompile(`^https://claude\.ai/code/session_[A-Za-z0-9]{1,64}$`)

// RemoteControlled is how kind's vendor controls a running session, or nil
// when Sproozi supports no remote control for it.
func RemoteControlled(kind NativeKind) *RemoteControl {
	h, err := Managed(kind)
	if err != nil {
		return nil
	}
	return h.Remote
}

// RemoteState is where a session's remote control stands.
type RemoteState string

const (
	// RemoteOff: not switched on.
	RemoteOff RemoteState = "off"
	// RemoteUnavailable: it can't be switched on; Reason says why.
	RemoteUnavailable RemoteState = "unavailable"
	// RemoteSignIn: it comes on once the person signs in inside the session.
	RemoteSignIn RemoteState = "sign-in"
	// RemoteConnecting: the harness is connecting to its vendor.
	RemoteConnecting RemoteState = "connecting"
	// RemoteOn: connected; Link opens the session.
	RemoteOn RemoteState = "on"
	// RemoteKept: a command failed, but remote control was on before it and
	// stays on.
	RemoteKept RemoteState = "kept"
	// RemoteFailed: the last attempt failed; Reason says why.
	RemoteFailed RemoteState = "failed"
)

// RemoteReason is a fixed reason for a state. The command line words it; none
// carries text from the sandbox.
type RemoteReason string

const (
	// RemoteReasonHarness: Sproozi has no remote control for the harness.
	RemoteReasonHarness RemoteReason = "harness"
	// RemoteReasonCredential: the gateway holds the harness's key or token;
	// vendors accept only the harness's own sign-in.
	RemoteReasonCredential RemoteReason = "credential"
	// RemoteReasonNotOffered: the cluster's administrator has not offered it.
	RemoteReasonNotOffered RemoteReason = "not-offered"
	// RemoteReasonLaunch: the execution started without it, so it needs a
	// stop and a resume.
	RemoteReasonLaunch RemoteReason = "launch"
	// RemoteReasonImage: the agent image is from before remote control.
	RemoteReasonImage RemoteReason = "image"
	// RemoteReasonTerminal: the harness's terminal is not at its prompt.
	RemoteReasonTerminal RemoteReason = "terminal"
	// RemoteReasonRefused: the harness or its vendor refused to connect.
	RemoteReasonRefused RemoteReason = "refused"
	// RemoteReasonRequest: the harness's request wasn't accepted as one that
	// remote control makes, by the gateway or perhaps by the vendor.
	RemoteReasonRequest RemoteReason = "request"
	// RemoteReasonWaiting: the harness was waiting to try again after attempts
	// that were refused, and didn't connect in time.
	RemoteReasonWaiting RemoteReason = "waiting"
	// RemoteReasonSwitchedOff: someone switched it off while this request, or
	// the one that it follows, waited for it to come on.
	RemoteReasonSwitchedOff RemoteReason = "switched-off"
	// RemoteReasonTimeout: the harness did not connect in time.
	RemoteReasonTimeout RemoteReason = "timeout"
)

// RemoteUnknownStatus is how the gateway answers a remote-control request of a
// shape it doesn't know. A vendor seldom answers so.
const RemoteUnknownStatus = http.StatusUnprocessableEntity

// RemoteStatus is a session's remote control as a placement reports it.
type RemoteStatus struct {
	State  RemoteState  `json:"state"`
	Reason RemoteReason `json:"reason,omitempty"`
	Link   string       `json:"link,omitempty"`
	// Pairing pairs another phone while on. It is a short-lived secret:
	// nothing logs, stores or audits a status that has one.
	Pairing *RemotePairing `json:"pairing,omitempty"`
}

// RemotePairing is a code that pairs one phone until it expires.
type RemotePairing struct {
	// Code is the short form a person types.
	Code string `json:"code"`
	// Scan, when the vendor gave one, is the long form a phone scans
	// (RemotePairingForm.ScanAddress).
	Scan    string    `json:"scan,omitempty"`
	Expires time.Time `json:"expires"`
}

// String hides the code from a log line.
func (RemotePairing) String() string { return "pairing code withheld" }

// GoString hides the code from a log line.
func (p RemotePairing) GoString() string { return p.String() }

// Settled reports a status that no longer changes by waiting.
func (s RemoteStatus) Settled() bool { return s.State != RemoteConnecting }

// Open reports a status in which the gateway goes on serving the vendor's
// requests: the harness is connected, or may still connect.
func (s RemoteStatus) Open() bool {
	return s.State == RemoteOn || s.State == RemoteConnecting || s.State == RemoteSignIn
}

// Validate checks a status for kind that came from a less trusted place: a
// known state and reason, and a link or pairing code only while on and only in
// the vendor's exact form. A session that is on may have no code, when the
// vendor gave none.
func (s RemoteStatus) Validate(kind NativeKind) error {
	invalid := errors.New("invalid remote control status")
	switch s.Reason {
	case "", RemoteReasonHarness, RemoteReasonCredential, RemoteReasonNotOffered, RemoteReasonLaunch,
		RemoteReasonImage,
		RemoteReasonTerminal, RemoteReasonRefused, RemoteReasonRequest, RemoteReasonWaiting,
		RemoteReasonTimeout, RemoteReasonSwitchedOff:
	default:
		return invalid
	}
	switch s.State {
	case RemoteOff, RemoteSignIn, RemoteConnecting, RemoteKept:
	case RemoteUnavailable, RemoteFailed:
		if s.Reason == "" {
			return invalid
		}
	case RemoteOn:
		if remote := RemoteControlled(kind); remote == nil || !remote.takes(s) {
			return invalid
		}
		return nil
	default:
		return invalid
	}
	if s.Link != "" || s.Pairing != nil {
		return invalid
	}
	return nil
}

// takes reports that the link and the pairing code of s, which is on, have
// the vendor's form.
func (r *RemoteControl) takes(s RemoteStatus) bool {
	if r.Link == nil {
		if s.Link != "" {
			return false
		}
	} else if !r.Link.MatchString(s.Link) {
		return false
	}
	if s.Pairing == nil {
		return true
	}
	return r.Pairing != nil && r.Pairing.Code.MatchString(s.Pairing.Code) && !s.Pairing.Expires.IsZero() &&
		(s.Pairing.Scan == "" || r.Pairing.Scan.MatchString(s.Pairing.Scan))
}

// RemoteOp is the supervisor operation that switches remote control on or off.
// Repeating either reports where it stands.
func RemoteOp(on bool) NativeOp {
	if on {
		return NativeRemoteOn
	}
	return NativeRemoteOff
}

// UnofferedRemote is why a launch of kind named name can't have remote control
// switched on, or empty when it can.
func UnofferedRemote(kind NativeKind, signsIn bool, task, name string) RemoteReason {
	switch {
	case RemoteControlled(kind) == nil:
		return RemoteReasonHarness
	case !signsIn:
		return RemoteReasonCredential
	case task != "" || name == "":
		// A task is launched without it: nobody watches a task.
		return RemoteReasonLaunch
	}
	return ""
}

// RemoteUnoffered is the status of a visit whose remote control can't be
// switched on.
func RemoteUnoffered(reason RemoteReason) RemoteStatus {
	return RemoteStatus{State: RemoteUnavailable, Reason: reason}
}

// DecodeRemoteReply reads the supervisor's reply to a remote-control
// operation on an active visit of kind.
func DecodeRemoteReply(data []byte, op NativeOp, kind NativeKind) (RemoteStatus, error) {
	reply, err := decodeNativeReply(data, op, NativeActive)
	if err != nil {
		return RemoteStatus{}, err
	}
	if reply.Remote == nil {
		return RemoteStatus{}, errors.New("native reply has no remote control status")
	}
	if reply.Remote.State == RemoteKept {
		return RemoteStatus{}, errors.New("native reply has a status that only the trusted side gives")
	}
	return *reply.Remote, reply.Remote.Validate(kind)
}

// remoteNamePattern is a name RemoteName makes.
var remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63} [0-9a-f]{8}$`)

// ValidRemoteName reports a name RemoteName makes.
func ValidRemoteName(name string) bool { return remoteNamePattern.MatchString(name) }

// LaunchesRemote reports that an interactive launch of kind can have remote
// control switched on while it runs. asked: the person asked for it as they
// started or resumed the session.
func LaunchesRemote(kind NativeKind, asked bool) bool {
	remote := RemoteControlled(kind)
	return remote != nil && (asked || !remote.AtLaunch)
}

// RemoteName is the name a session of kind has in its vendor's list: its
// repository and the first eight characters of its ID. It is empty for a
// launch that can't have remote control (LaunchesRemote), so an executor older
// than the launch's field still takes its sessions.
func RemoteName(kind NativeKind, repository, sessionID string, asked bool) string {
	if !LaunchesRemote(kind, asked) {
		return ""
	}
	kept := strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r)) {
			return r
		}
		return '-'
	}, repository)
	kept = strings.TrimLeft(kept, "._-")
	kept = kept[:min(len(kept), 64)]
	if kept == "" {
		kept = nativeContextName
	}
	return kept + " " + sessionID[:min(len(sessionID), 8)]
}

// remoteHostLimit bounds RemoteHostname, well within a host name's 63 bytes.
const remoteHostLimit = 40

// RemoteHostname is the host name of a sandbox whose harness gives its vendor
// the host name as the session's name: name as RemoteName makes it, in the form
// of a DNS label, such as repository-0a7c5e1e. It is empty for every other
// launch, whose sandbox keeps its host name.
func RemoteHostname(kind NativeKind, name string) string {
	if remote := RemoteControlled(kind); remote == nil || !remote.AtLaunch || !ValidRemoteName(name) {
		return ""
	}
	repository, id, _ := strings.Cut(strings.ToLower(name), " ")
	repository = strings.NewReplacer(".", "-", "_", "-").Replace(repository)
	repository = strings.Trim(repository[:min(len(repository), remoteHostLimit-len(id)-1)], "-")
	return repository + "-" + id
}

// Bounds that a sandbox that doesn't answer can't extend. The supervisor
// answers at once, except that switching on waits there for switching off,
// which takes it up to 15 seconds: remoteOnWait is longer than that. The
// harness may tell its vendor that the session ended for remoteOffWait;
// closing the gateway then has remoteCloseWait of its own.
const (
	remoteOnWait    = 20 * time.Second
	remoteOffWait   = 2 * time.Second
	remoteCloseWait = 10 * time.Second
)

// noNativeOp is how native-session in an agent image answers an operation that
// came after it. An image of v0.3.2 does so for both remote-control ones.
const noNativeOp = "unknown native session operation"

// CloseRemote makes the gateway refuse the vendor's requests, also when the
// caller has gone.
func CloseRemote(ctx context.Context, gate func(context.Context, bool) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteCloseWait)
	defer cancel()
	return gate(ctx, false)
}

// SwitchRemote switches an active visit's remote control. gate makes the
// gateway serve or refuse the vendor's requests, and control reaches the
// visit's supervisor. To switch it on, the caller has opened the gate, and a
// harness that answers keeps it open only while it is connected or still
// connecting. After an error the caller closes the gate, unless remote control
// was on before. This
// waits for the sandbox, so the caller holds no lock that a stop or a
// cancellation needs.
func SwitchRemote(ctx context.Context, kind NativeKind, on bool, gate func(context.Context, bool) error,
	control NativeControl) (RemoteStatus, error) {
	if !on {
		// Asked first, because the harness ends the session in the vendor's
		// list with a request that the gateway refuses once it is closed.
		asked, cancel := context.WithTimeout(ctx, remoteOffWait)
		_, _ = control(asked, NativeRemoteOff)
		cancel()
		return RemoteStatus{State: RemoteOff}, CloseRemote(ctx, gate)
	}
	asked, cancel := context.WithTimeout(ctx, remoteOnWait)
	data, err := control(asked, NativeRemoteOn)
	cancel()
	var status RemoteStatus
	if err == nil {
		status, err = DecodeRemoteReply(data, NativeRemoteOn, kind)
	} else if strings.Contains(err.Error(), noNativeOp) {
		status, err = RemoteUnoffered(RemoteReasonImage), nil
	} else if errors.Is(asked.Err(), context.DeadlineExceeded) {
		err = errors.New("the session's sandbox didn't answer")
	}
	if err != nil {
		return status, err
	}
	if !status.Open() {
		return status, CloseRemote(ctx, gate)
	}
	return status, nil
}
