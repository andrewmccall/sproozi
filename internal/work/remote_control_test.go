package work

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/google/uuid"
)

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
	if want := harness.RemoteName(v.Harness, repositorySproozi, v.ID); p.remoteName != want || !p.remote {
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
