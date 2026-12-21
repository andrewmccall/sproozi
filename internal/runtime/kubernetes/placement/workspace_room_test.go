package placement

import (
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/session"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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

// A workspace larger than the most a save can hold gives a save that most, never less.
func TestAWorkspaceOverTheLargestSaveGivesTheLargestRoom(t *testing.T) {
	t.Parallel()
	p, _, _, _, _ := setup(t)
	for size, want := range map[int64]int64{
		256 << 20:              256 << 20,
		checkpoint.MaxRoom:     checkpoint.MaxRoom,
		2 * checkpoint.MaxRoom: checkpoint.MaxRoom,
	} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "workspace",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				SizeLimit: resource.NewQuantity(size, resource.BinarySI)}}}}}}
		if got := p.room(pod); got != want {
			t.Errorf("a %d byte workspace gives %d bytes of room, not %d", size, got, want)
		}
	}
}
