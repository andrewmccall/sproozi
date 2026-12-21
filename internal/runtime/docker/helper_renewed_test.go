package docker

import (
	"context"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
)

// A checkpoint helper killed alone, before the stop or while it saves, says nothing
// about the work: the volume is still there, so a new helper saves it.
func TestAHelperKilledAloneCostsNoWork(t *testing.T) {
	t.Parallel()
	for name, during := range map[string]bool{"before the stop": false, "while it saves": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newDeadlineVisit(t, harness.NativeCodex, false, deadlineReport)
			killed := v.helper(t)
			kill := func() {
				killed.State.Running, killed.State.Pid, killed.State.Status, killed.State.ExitCode = false, 0, exitedStatus, 137
			}
			if during {
				capture := v.f.helper
				v.f.helper = func(ctx context.Context, args []string) ([]byte, error) {
					if killed.State.Running {
						kill()
						return nil, exitCoded(137)
					}
					return capture(ctx, args)
				}
			} else {
				kill()
			}
			stopped := v.stop(t)
			if stopped.CheckpointDigest == "" || stopped.Exit.Lost == session.LostAll ||
				stopped.Exit.Output == (*session.Exit)(nil).Unsaved().Output {
				t.Fatalf("stopped %+v, exit %+v, log %q", stopped.CheckpointDigest, stopped.Exit, v.log)
			}
			if v.f.containers[killed.ID] != nil {
				t.Error("the killed helper was kept beside its replacement")
			}
		})
	}
}
