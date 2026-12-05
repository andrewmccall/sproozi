package placement

import (
	"errors"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/registry"
	"github.com/andrewmccall/sproozi/internal/session/profile"
)

// An executor restarted with other instructions still ends the visits it
// started under the old ones: their launches and registrations name the old
// digest, and an end checks them against each other, not against the
// executor's. Restarted with another template or harness, it cannot: every
// read of an old registration refuses it, so stop and cancel fail until the
// previous template or harness is restored (ADR 0087). This records what
// each end answers.
func TestEndsOfAnActiveVisitAfterTheExecutorsBindingChanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*Config)
		want   profile.Code
	}{
		{"instructions", func(c *Config) { c.InstructionDigest = registry.InstructionsDigest("new approved instructions") }, ""},
		{"template", func(c *Config) { c.TemplateName = "portable-codex-next" }, profile.CodeConflict},
		{"harness", func(c *Config) { c.Harness = harness.NativeClaude }, profile.CodeInvalid},
	} {
		for _, end := range []string{"stop", "cancel"} {
			t.Run(tc.name+"/"+end, func(t *testing.T) {
				t.Parallel()
				p, _, e, l, data := setup(t)
				i, err := p.Prepare(t.Context(), l, data)
				if err != nil {
					t.Fatal(err)
				}
				activate(t, p, l, i)
				config := p.config
				if err = p.Close(); err != nil {
					t.Fatal(err)
				}
				tc.change(&config)
				reopened, err := Open(config)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				reopened.exec, reopened.helperEndWait = e, 300*time.Millisecond
				if end == "stop" {
					_, err = reopened.Stop(t.Context(), l, i)
				} else {
					_, err = reopened.Abort(t.Context(), l, i)
				}
				var rejection *profile.Rejection
				switch {
				case tc.want == "" && err != nil:
					t.Fatalf("%s after the %s changed: %v", end, tc.name, err)
				case tc.want != "" && (!errors.As(err, &rejection) || rejection.Code != tc.want):
					t.Fatalf("%s after the %s changed answered %v, want %s", end, tc.name, err, tc.want)
				}
			})
		}
	}
}
