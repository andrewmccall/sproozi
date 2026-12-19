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
	// Link is the exact form of the vendor's address for a session. The
	// sandbox reports the address, so one of any other form is refused.
	Link *regexp.Regexp
}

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
	// RemoteReasonTerminal: the harness's terminal is not at its prompt.
	RemoteReasonTerminal RemoteReason = "terminal"
	// RemoteReasonRefused: the harness or its vendor refused to connect.
	RemoteReasonRefused RemoteReason = "refused"
	// RemoteReasonRequest: the gateway refused the harness's request, because
	// it isn't one that remote control is known to make.
	RemoteReasonRequest RemoteReason = "request"
	// RemoteReasonTimeout: the harness did not connect in time.
	RemoteReasonTimeout RemoteReason = "timeout"
)

// RemoteUnknownStatus is how the gateway answers a remote-control request of a
// shape it doesn't know. The supervisor tells it from a vendor's refusal.
const RemoteUnknownStatus = http.StatusUnprocessableEntity

// RemoteStatus is a session's remote control as a placement reports it.
type RemoteStatus struct {
	State  RemoteState  `json:"state"`
	Reason RemoteReason `json:"reason,omitempty"`
	Link   string       `json:"link,omitempty"`
}

// Settled reports a status that no longer changes by waiting.
func (s RemoteStatus) Settled() bool { return s.State != RemoteConnecting }

// Validate checks a status for kind that came from a less trusted place: a
// known state and reason, and a link only while on and only in the exact form
// of the vendor's address.
func (s RemoteStatus) Validate(kind NativeKind) error {
	invalid := errors.New("invalid remote control status")
	switch s.Reason {
	case "", RemoteReasonHarness, RemoteReasonCredential, RemoteReasonNotOffered, RemoteReasonLaunch,
		RemoteReasonTerminal, RemoteReasonRefused, RemoteReasonRequest, RemoteReasonTimeout:
	default:
		return invalid
	}
	switch s.State {
	case RemoteOff, RemoteSignIn, RemoteConnecting:
	case RemoteUnavailable, RemoteFailed:
		if s.Reason == "" {
			return invalid
		}
	case RemoteOn:
		remote := RemoteControlled(kind)
		if remote == nil || !remote.Link.MatchString(s.Link) {
			return invalid
		}
		return nil
	default:
		return invalid
	}
	if s.Link != "" {
		return invalid
	}
	return nil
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
	return *reply.Remote, reply.Remote.Validate(kind)
}

// remoteNamePattern is a name RemoteName makes.
var remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63} [0-9a-f]{8}$`)

// ValidRemoteName reports a name RemoteName makes.
func ValidRemoteName(name string) bool { return remoteNamePattern.MatchString(name) }

// RemoteName is the name a session of kind has in its vendor's list: its
// repository and the first eight characters of its ID. It is empty for a kind
// without remote control, so an executor older than the launch's field still
// takes its sessions.
func RemoteName(kind NativeKind, repository, sessionID string) string {
	if RemoteControlled(kind) == nil {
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
		kept = "sproozi"
	}
	return kept + " " + sessionID[:min(len(sessionID), 8)]
}

// Bounds of switching off. The harness may tell its vendor that the session
// ended for remoteOffWait, which a sandbox that doesn't answer can't extend;
// closing the gateway then has remoteCloseWait of its own.
const (
	remoteOffWait   = 2 * time.Second
	remoteCloseWait = 10 * time.Second
)

// CloseRemote makes the gateway refuse the vendor's requests, also when the
// caller has gone.
func CloseRemote(ctx context.Context, gate func(context.Context, bool) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteCloseWait)
	defer cancel()
	return gate(ctx, false)
}

// SwitchRemote switches an active visit's remote control. gate makes the
// gateway serve or refuse the vendor's requests, and control reaches the
// visit's supervisor. The gateway stays open only while the harness is
// connected or still connecting.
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
	if err := gate(ctx, true); err != nil {
		return RemoteStatus{}, err
	}
	data, err := control(ctx, NativeRemoteOn)
	var status RemoteStatus
	if err == nil {
		status, err = DecodeRemoteReply(data, NativeRemoteOn, kind)
	}
	if err != nil || status.State == RemoteUnavailable || status.State == RemoteFailed {
		return status, errors.Join(err, CloseRemote(ctx, gate))
	}
	return status, nil
}
