package placement

import (
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session"
)

// A saved session that holds more than the Pod's workspace is refused at its
// restore, naming both sizes and the setting to raise: a refusal the CLI shows, and
// that leaves the session stopped with its save, not a failure it can't explain.
func TestASaveLargerThanThePodsWorkspaceIsRefusedNamingTheLimit(t *testing.T) {
	t.Parallel()
	p, kube, _, l, data := setup(t)
	meta, err := checkpoint.Inspect(data, fixtureMax)
	if err != nil || meta.Unpacked < 2 {
		t.Fatalf("fixture: %+v %v", meta, err)
	}
	kube.workspaceBytes = meta.Unpacked - 1
	_, err = p.Prepare(t.Context(), l, data)
	var refused *session.StartRefused
	if !errors.As(err, &refused) {
		t.Fatalf("a save larger than the workspace: %v", err)
	}
	if strings.Contains(refused.Error(), "continue it on this machine") {
		t.Fatalf("the reason names the way on the reply names: %v", refused)
	}
	for _, want := range []string{"ephemeralWorkspace.sizeLimit", "MiB of room once restored, more than the"} {
		if !strings.Contains(refused.Error(), want) {
			t.Errorf("the refusal %q doesn't name %q", refused.Error(), want)
		}
	}

	p, kube, _, l, data = setup(t)
	kube.workspaceBytes = meta.Unpacked
	if _, err = p.Prepare(t.Context(), l, data); err != nil {
		t.Errorf("a save that fits its workspace: %v", err)
	}
}
