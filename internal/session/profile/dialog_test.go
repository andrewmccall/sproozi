package profile

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// askingBackend is a placement whose active visit shows a dialog.
type askingBackend struct {
	retainedBackend
	dialog string
	// leavesOut is what a save would leave out.
	leavesOut *workspace.Omissions
}

func (p *askingBackend) LeavesOut(context.Context, session.Launch, session.Incarnation) (*workspace.Omissions, error) {
	return p.leavesOut, nil
}

func (p *askingBackend) OpenDialog(context.Context, session.Launch, session.Incarnation) (string, error) {
	return p.dialog, nil
}

// The executor tells home what a stop would wait for. One older than the
// question, or whose placement can't tell, reports nothing, so its stop goes
// on as it always did.
func TestAnOpenDialogCrossesTheProtocol(t *testing.T) {
	t.Parallel()
	const dialog = "an open dialog to be closed"
	same := func(h http.Handler) http.Handler { return h }
	older := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/"+actionDialog || r.URL.Path == "/v1/"+actionLeavesOut {
				w.Header().Set(headerContentType, jsonMedia)
				writeError(w, http.StatusNotFound, CodeInvalid)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	data, digest := artifact(t)
	plain := retainedBackend{data: data, digest: digest}
	out := &workspace.Omissions{Count: 1, Listed: []workspace.Omission{{Path: ".git", Reason: "an unfinished merge"}}}
	for name, tc := range map[string]struct {
		backend session.Placement
		wrap    func(http.Handler) http.Handler
		want    string
	}{
		"open":           {&askingBackend{retainedBackend: plain, dialog: dialog, leavesOut: out}, same, dialog},
		"none":           {&askingBackend{retainedBackend: plain}, same, ""},
		"cannot tell":    {&retainedBackend{data: data, digest: digest}, same, ""},
		"older executor": {&askingBackend{retainedBackend: plain, dialog: dialog, leavesOut: out}, older, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, l, i := activeExitFixture(t, tc.backend, tc.wrap)
			if got, err := c.OpenDialog(t.Context(), l, i); err != nil || got != tc.want {
				t.Fatalf("open dialog: %q %v, want %q", got, err, tc.want)
			}
			if got, err := c.LeavesOut(t.Context(), l, i); err != nil || (got != nil) != (tc.want != "") || got != nil && !reflect.DeepEqual(got, out) {
				t.Fatalf("leaves out %+v, %v", got, err)
			}
		})
	}
}
