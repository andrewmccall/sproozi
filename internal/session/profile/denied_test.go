package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session"
)

const (
	limitedReason = "the cluster refused it, because it has a usage limit for " + testCapability + " and this session has none or a larger one"
	bareReason    = "the cluster refused it without saying why"
	deniedLimited = `{"version":1,"error":"denied","limited":["` + testCapability + `"]}`
	deniedBare    = `{"version":1,"error":"denied"}`
)

// deniedReason is what a denied start's error tells the coordinator, and ""
// for an error that is not the refusal of a start.
func deniedReason(err error) string {
	refused, ok := errors.AsType[*session.StartRefused](err)
	if !ok {
		return ""
	}
	return refused.Reason
}

// A denial names only capabilities whose limit is its only cause, and a
// capability the executor doesn't grant or an allowance that is spent leaves
// it bare (ADR 0104).
func TestCheckLimitsNamesOnlyWhatItLimits(t *testing.T) {
	t.Parallel()
	five := session.Allowance{Units: session.Limit{Bounded: true, Value: 5}}
	ten := session.Allowance{Units: session.Limit{Bounded: true, Value: 10}}
	cost := session.Allowance{CostMicros: session.Limit{Bounded: true, Value: 5}}
	spent := session.Allowance{Units: session.Limit{Bounded: true}}
	type allowances = map[string]session.Allowance
	for name, c := range map[string]struct {
		asked, executor, policy allowances
		denied                  bool
		limited                 []string
	}{
		"no limits":          {allowances{"a": {}, "b": {}}, allowances{"a": {}, "b": {}}, allowances{"a": {}, "b": {}}, false, nil},
		"within the limit":   {allowances{"a": five}, allowances{"a": ten}, allowances{"a": five}, false, nil},
		"executor limit":     {allowances{"a": {}, "b": {}}, allowances{"a": {}, "b": five}, allowances{"a": {}, "b": {}}, true, []string{"b"}},
		"policy limit":       {allowances{"a": ten, "b": {}}, allowances{"a": {}, "b": {}}, allowances{"a": five, "b": {}}, true, []string{"a"}},
		"cost limit":         {allowances{"a": five}, allowances{"a": {}}, allowances{"a": cost}, true, []string{"a"}},
		"both, once and all": {allowances{"b": {}, "a": {}}, allowances{"a": five, "b": five}, allowances{"a": five, "b": {}}, true, []string{"a", "b"}},
		"one not granted":    {allowances{"a": {}, "b": {}}, allowances{"a": five}, allowances{"a": {}, "b": {}}, true, nil},
		"one spent":          {allowances{"a": {}, "b": spent}, allowances{"a": five, "b": five}, allowances{"a": {}, "b": {}}, true, nil},
	} {
		limit := func(of allowances) func(string) (session.Allowance, bool) {
			return func(name string) (session.Allowance, bool) { a, ok := of[name]; return a, ok }
		}
		err := CheckLimits(c.asked, limit(c.executor), limit(c.policy))
		rejection, denied := errors.AsType[*Rejection](err)
		if denied != c.denied || denied && (rejection.Code != CodeDenied || !slices.Equal(rejection.Limited, c.limited)) {
			t.Errorf("%s: %+v, want denied %t naming %q", name, err, c.denied, c.limited)
		}
	}
}

// Each action an executor may deny, and each cause: only a denied prepare or
// activate is the refusal of a start, and only a usage limit is named.
func TestADeniedStartIsARefusalNamingOnlyALimit(t *testing.T) {
	t.Parallel()
	limited := &Rejection{Code: CodeDenied, Limited: []string{testCapability}}
	bare := &Rejection{Code: CodeDenied}
	prepare := func(c *Client, l session.Launch, data []byte) error {
		_, err := c.Prepare(context.Background(), l, data)
		return err
	}
	inspect := func(c *Client, l session.Launch, _ []byte) error {
		_, err := c.Inspect(context.Background(), l)
		return err
	}
	unlimited := func(l *session.Launch) { l.Allowances = session.Allowances{testCapability: {}} }
	for name, c := range map[string]struct {
		change  func(*session.Launch)
		backend error
		call    func(*Client, session.Launch, []byte) error
		want    string
	}{
		"executor limit":           {unlimited, nil, prepare, limitedReason},
		"policy limit":             {nil, limited, prepare, limitedReason},
		"other cause":              {nil, bare, prepare, bareReason},
		"other instructions":       {func(l *session.Launch) { l.InstructionDigest = strings.Repeat("b", 64) }, nil, prepare, bareReason},
		"instructions and a limit": {func(l *session.Launch) { unlimited(l); l.InstructionDigest = strings.Repeat("b", 64) }, nil, prepare, bareReason + " ("},
		"inspect":                  {nil, limited, inspect, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, backend, _, l, data := fixture(t)
			if c.change != nil {
				c.change(&l)
			}
			backend.failure = c.backend
			err := c.call(client, l, data)
			remoteCode(t, err, CodeDenied, http.StatusForbidden)
			got := deniedReason(err)
			if strings.HasSuffix(c.want, "(") && strings.HasPrefix(got, c.want) && strings.Contains(got, "none for "+testCapability) {
				return
			}
			if got != c.want || (c.want != "") != errors.Is(err, session.ErrStartRefused) || errors.Is(err, session.ErrStartEnded) {
				t.Fatalf("%v: refusal %q, want %q", err, got, c.want)
			}
		})
	}
}

// Mixed versions. An older client never gets the field, which it would refuse
// the whole answer for; an older executor's bare denial still refuses the
// start. Any other answer, or a denial that names what the launch never
// asked for, is no refusal, so the start stays pending.
func TestDeniedAnswersAreCheckedLikeAnyOther(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"limited":             {http.StatusForbidden, deniedLimited, limitedReason},
		"older executor":      {http.StatusForbidden, deniedBare, bareReason},
		"401":                 {http.StatusUnauthorized, deniedBare, ""},
		"426":                 {http.StatusUpgradeRequired, deniedBare, ""},
		"503":                 {http.StatusServiceUnavailable, deniedBare, ""},
		"200":                 {http.StatusOK, deniedBare, ""},
		"unknown code":        {http.StatusForbidden, `{"version":1,"error":"forbidden_here"}`, ""},
		"unknown field":       {http.StatusForbidden, `{"version":1,"error":"denied","why":"x"}`, ""},
		"a proxy's answer":    {http.StatusForbidden, `{"message":"no"}`, ""},
		"unasked capability":  {http.StatusForbidden, `{"version":1,"error":"denied","limited":["mcp.other"]}`, ""},
		"repeated capability": {http.StatusForbidden, `{"version":1,"error":"denied","limited":["` + testCapability + `","` + testCapability + `"]}`, ""},
		"limited conflict":    {http.StatusConflict, `{"version":1,"error":"conflict","limited":["` + testCapability + `"]}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, _, _, l, data := wrappedFixture(t, func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(headerContentType, jsonMedia)
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(c.body))
				})
			})
			_, err := client.Prepare(t.Context(), l, data)
			if got := deniedReason(err); err == nil || got != c.want || errors.Is(err, session.ErrStartRefused) != (c.want != "") {
				t.Fatalf("%d %s: %v, refusal %q", c.status, c.body, err, got)
			}
		})
	}
}

// What an executor writes for a denied start, to this client and to one from
// before the field.
func TestADenialNamesLimitsOnlyToAClientThatKnowsTheField(t *testing.T) {
	t.Parallel()
	for known, want := range map[string]string{strings.Join(laterFields, ","): deniedLimited, "": deniedBare,
		"exit.lost,checkpointInfo.interrupted": deniedBare} {
		c, backend, _, l, data := fixture(t)
		backend.failure = &Rejection{Code: CodeDenied, Limited: []string{testCapability}}
		body, err := json.Marshal(request{Version: protocolVersion, Launch: l, Checkpoint: data})
		if err != nil {
			t.Fatal(err)
		}
		status, got := postAs(t, c, actionPrepare, known, body)
		// Leaving a field out may reorder the others.
		var fields, wanted map[string]any
		if json.Unmarshal([]byte(got), &fields) != nil || json.Unmarshal([]byte(want), &wanted) != nil {
			t.Fatalf("not JSON: %s", got)
		}
		if status != http.StatusForbidden || !reflect.DeepEqual(fields, wanted) {
			t.Errorf("a client that knows %q got %d %s, want %s", known, status, got, want)
		}
	}
}

// postAs posts body to action as a client that knows the later fields named.
func postAs(t *testing.T, c *Client, action, known string, body []byte) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.base+"/v1/"+action, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(headerAuthorization, bearerPrefix+testToken)
	r.Header.Set(headerContentType, jsonMedia)
	r.Header.Set(knownFieldsHeader, known)
	answer, err := c.http.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	got, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode, string(got)
}
