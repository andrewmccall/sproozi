package work

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A retained session of a project that no longer admits this installation
// stays hidden from list and info, but its owner can remove it, so it does
// not keep its place in maxSessions and retainedBytes until an administrator
// restores the membership. Project membership is the installation's, not the
// caller's: the home principal's authorization is what admits a removal,
// and the work token, or a caller the home's review rejects, still cannot
// remove it.
func TestOwnerRemovesASessionOfARevokedProject(t *testing.T) {
	t.Parallel()
	c, _ := projectFixture(t)
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	v, err := submitRetained(t, o, CallerHome, projectRequest("sproozi-dev"))
	if err != nil {
		t.Fatal(err)
	}
	waitPhase(t, o, v.ID, phaseRetained)
	if err = o.Close(); err != nil {
		t.Fatal(err)
	}
	d := c.Projects["sproozi-dev"]
	d.Members = []string{"another-installation"}
	c.Projects["sproozi-dev"] = d
	o = openOwner(t, c)
	if listed, err := o.List(t.Context(), SessionQuery{}); err != nil || len(listed) != 0 {
		t.Fatalf("list shows a revoked project's session: %+v %v", listed, err)
	}
	taskToken, home := strings.Repeat("t", 32), strings.Repeat("h", 32)
	h, err := NewHandler(o, taskToken, homeToken(home))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token string
		want  int
	}{{taskToken, http.StatusForbidden}, {strings.Repeat("x", 32), http.StatusUnauthorized}, {home, http.StatusOK}} {
		b, _ := json.Marshal(map[string]string{"id": v.ID})
		r := httptest.NewRequest(http.MethodPost, "/work/remove", strings.NewReader(string(b)))
		r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("remove with token %q…: %d %s, want %d", tc.token[:1], w.Code, w.Body.String(), tc.want)
		}
		if tc.want != http.StatusOK && !o.recorded(v.ID) {
			t.Fatalf("a refused removal removed the session")
		}
	}
	assertRemoved(t, c, o, v.ID, v.ExecutionID)
}
