package work

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/google/uuid"
)

// A harness that needs a launch for remote control gets one only when the
// person asks, and each resume is asked again.
func TestRemoteControlIsAskedForAtEachLaunch(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	o := openOwner(t, c)
	s := executorServer(t, c, p, o)
	q := interactiveRequest()
	q.RemoteControl = true
	v := startInteractive(t, o, q)
	named := func() string {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.launches[len(p.launches)-1].RemoteName
	}
	if want := harness.RemoteName(v.Harness, repositorySproozi, v.ID, true); want == "" || named() != want {
		t.Fatalf("started as %q, want %q", named(), want)
	}
	for _, asked := range []bool{false, true} {
		if _, err := o.Stop(t.Context(), v.ID, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		if status, body := send(t, s, surfaceHome, "/work/resume", resumption{ID: v.ID, OperationID: uuid.NewString(),
			RemoteControl: asked}); status != http.StatusOK {
			t.Fatalf("resume: %d %s", status, body)
		}
		waitPhase(t, o, v.ID, phaseActive)
		if want := harness.RemoteName(v.Harness, repositorySproozi, v.ID, asked); named() != want {
			t.Fatalf("resumed, asked %v, as %q, want %q", asked, named(), want)
		}
	}
	task := taskRequest()
	task.RemoteControl = true
	if _, err := o.Submit(t.Context(), task); code(err) != profile.CodeInvalid {
		t.Fatalf("a task asks for remote control: %v", err)
	}
}

// The owner switches a session's remote control on the visit an attachment
// reaches, names it for its repository, and has none of an ended session.
func TestRemoteControlOfAnInteractiveSession(t *testing.T) {
	t.Parallel()
	c, p := fixture(t)
	c.Harness = harness.NativeClaude
	o := openOwner(t, c)
	s := executorServer(t, c, p, o)
	q := interactiveRequest()
	q.Harness = harness.NativeClaude
	v := startInteractive(t, o, q)
	status, body := send(t, s, surfaceHome, "/work/"+profile.ActionRemoteOn, reference{ID: v.ID})
	var remote harness.RemoteStatus
	if err := json.Unmarshal(body, &remote); err != nil || status != http.StatusOK || remote.Validate(v.Harness) != nil ||
		remote.State != harness.RemoteOn {
		t.Fatalf("on: %d %s", status, body)
	}
	if want := harness.RemoteName(v.Harness, repositorySproozi, v.ID, false); p.remoteName != want || !p.remote {
		t.Fatalf("named %q, want %q; on %v", p.remoteName, want, p.remote)
	}
	if status, body = send(t, s, surfaceHome, "/work/"+profile.ActionRemoteOff, reference{ID: v.ID}); status != http.StatusOK || p.remote {
		t.Fatalf("off: %d %s", status, body)
	}
	if _, err := o.Cancel(t.Context(), v.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if status, _ = send(t, s, surfaceHome, "/work/"+profile.ActionRemoteOn, reference{ID: v.ID}); status != http.StatusConflict {
		t.Fatalf("an ended session: %d", status)
	}
}
