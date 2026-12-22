package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

// losingBackend stops a visit whose harness ended and whose work is lost.
type losingBackend struct{ *retainedBackend }

func (p losingBackend) Stop(ctx context.Context, l session.Launch, i session.Incarnation) (session.Stopped, error) {
	s, err := p.retainedBackend.Stop(ctx, l, i)
	s.Exit = &session.Exit{Code: 3, Lost: session.LostAll}
	return s, err
}

// A client of v0.3.2 refuses an answer with a field it doesn't know, so a stop
// tells what an exit lost only to a client that knows the field.
func TestStopTellsWhatIsLostToAClientThatKnowsIt(t *testing.T) {
	t.Parallel()
	data, digest := artifact(t)
	c, l, i := activeExitFixture(t, losingBackend{&retainedBackend{data: data, digest: digest}},
		func(h http.Handler) http.Handler { return h })
	stopped, err := c.Stop(t.Context(), l, i)
	if err != nil || stopped.Exit == nil || stopped.Exit.Lost != session.LostAll {
		t.Fatalf("a current client: %+v %v", stopped.Exit, err)
	}
	body, err := json.Marshal(request{Version: protocolVersion, Launch: l, Incarnation: &i})
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.base+"/v1/"+actionStop, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(headerAuthorization, bearerPrefix+testToken)
	r.Header.Set(headerContentType, jsonMedia)
	answer, err := c.http.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	var got response
	if err = json.NewDecoder(answer.Body).Decode(&got); err != nil || answer.StatusCode != http.StatusOK {
		t.Fatalf("an older client: %d %v", answer.StatusCode, err)
	}
	if got.Stopped == nil || got.Stopped.Exit == nil || *got.Stopped.Exit != (session.Exit{Code: 3}) ||
		!slices.Equal(got.Checkpoint, data) {
		t.Fatalf("an older client's answer: %+v", got.Stopped)
	}
}

func TestForClientLeavesOutOnlyTheFieldsAClientDoesNotKnow(t *testing.T) {
	t.Parallel()
	const answer = `[{"id":"a","lost":1.50,"exit":{"code":3,"lost":"all"}},{"exit":{"code":0},"output":"\u003clost"}]`
	for name, tc := range map[string]struct{ known, answer, want string }{
		"older":                 {"", answer, `[{"exit":{"code":3},"id":"a","lost":1.50},{"exit":{"code":0},"output":"\u003clost"}]`},
		"current":               {strings.Join(laterFields, ","), answer, answer},
		"newer":                 {"x.y," + strings.Join(laterFields, ","), answer, answer},
		"older, remote control": {"", `[{"id":"a","remoteOn":true}]`, `[{"id":"a"}]`},
		"older, nothing":        {"", `[ {"z":1, "a":2} ]`, `[ {"z":1, "a":2} ]`},
	} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://executor.test/work/list", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set(knownFieldsHeader, tc.known)
		got, err := ForClient(r, []byte(tc.answer))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %s %v", name, got, err)
		}
	}
}
