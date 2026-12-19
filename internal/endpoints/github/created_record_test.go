package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
)

const createdPullRequestURL = "https://github.com/andrewmccall/home-ops/pull/42"

// createCase is one way to create a pull request, with the names of its
// upstream create and read-back.
type createCase struct {
	request          recordedCase
	create, readBack string
	created          string // GitHub's reply to the create
	// readBackWithBase is the read-back of the pull request with that base.
	readBackWithBase func(base string) string
	status           int
}

func createCases(t *testing.T) map[string]createCase {
	t.Helper()
	graphQLCreate, err := json.Marshal(map[string]any{
		"query": `mutation PullRequestCreate($input: CreatePullRequestInput!) { createPullRequest(input: $input) { pullRequest { id url } } }`,
		"variables": map[string]any{"input": map[string]any{"baseRefName": "main", "headRefName": "sproozi/run-abc-uid/a",
			"repositoryId": "R_fixture", "title": "fixture change"}}})
	if err != nil {
		t.Fatal(err)
	}
	const head, sha = "sproozi/run-abc-uid/a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	restPullRequest := func(base string) string {
		return `{"number":42,"html_url":"` + createdPullRequestURL + `","head":{"ref":"` + head + `","sha":"` + sha +
			`"},"base":{"ref":"` + base + `","repo":{"full_name":"andrewmccall/home-ops"}}}`
	}
	return map[string]createCase{
		"rest": {request: recordedCase{method: http.MethodPost, target: "https://api.github.com/repos/andrewmccall/home-ops/pulls",
			body: `{"title":"t","head":"sproozi/run-abc-uid/a","base":"main"}`, units: 5},
			create: upstreamRESTCreate, readBack: upstreamRESTReadback, status: http.StatusCreated,
			created: restPullRequest("main"), readBackWithBase: restPullRequest},
		"graphql": {request: recordedCase{method: http.MethodPost, target: "https://api.github.com/graphql",
			body: string(graphQLCreate), units: 5},
			create: upstreamGraphQLCreate, readBack: "graphql.readback", status: http.StatusOK,
			created: `{"data":{"createPullRequest":{"pullRequest":{"id":"PR_fixture","url":"` + createdPullRequestURL + `"}}}}`,
			readBackWithBase: func(base string) string {
				return `{"data":{"repository":{"pullRequest":{"number":42,"url":"` + createdPullRequestURL + `","headRefName":"` + head +
					`","headRefOid":"` + sha + `","baseRefName":"` + base + `","repository":{"nameWithOwner":"andrewmccall/home-ops"}}}}}`
			}},
	}
}

// A workload that leaves while GitHub creates its pull request, or while the
// gateway reads it back, does not change what is recorded: the pull request
// exists, so the record allows it and names it.
func TestAPullRequestCreatedForAWorkloadThatLeftIsRecorded(t *testing.T) {
	for name, tc := range createCases(t) {
		for _, leavesAt := range []string{tc.create, tc.readBack} {
			t.Run(name+"/leaves at "+leavesAt, func(t *testing.T) {
				ctx, leave := context.WithCancel(context.Background())
				defer leave()
				reply := status(http.StatusOK, tc.readBackWithBase("main"))
				if leavesAt == tc.create {
					reply = status(tc.status, tc.created)
				}
				request := tc.request
				request.ctx = ctx
				request.replies = map[string]func(*http.Request) (*http.Response, error){
					leavesAt: func(r *http.Request) (*http.Response, error) {
						leave()
						if err := r.Context().Err(); err != nil {
							return nil, err
						}
						return reply(r)
					}}
				served := serveRecorded(t, request)
				if len(served.events) != 1 {
					t.Fatalf("recorded %d events, want 1", len(served.events))
				}
				if e := served.events[0]; !e.Allowed || e.Outcome != audit.Served || e.ArtifactURL != createdPullRequestURL {
					t.Fatalf("GitHub created %s, but the record is %s", createdPullRequestURL, eventJSON(t, e))
				}
			})
		}
	}
}

// A workload that left before the create was sent creates nothing.
func TestAWorkloadThatLeftBeforeTheCreateCreatesNothing(t *testing.T) {
	for name, tc := range createCases(t) {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			leave()
			request := tc.request
			request.ctx, request.units = ctx, 0
			served := serveRecorded(t, request)
			for _, call := range served.calls {
				if call == tc.create {
					t.Fatalf("sent %v for a workload that had left", served.calls)
				}
			}
			if len(served.events) != 1 || served.events[0].Allowed {
				t.Fatalf("recorded %+v, want one refusal", served.events)
			}
		})
	}
}

// A read-back that cannot be made leaves the pull request unproven, not
// uncreated: the workload gets GitHub's reply, and the record allows the
// request, names the pull request as unverified and leaves artifactURL empty.
func TestAReadBackThatFailsIsRecordedAsUnverified(t *testing.T) {
	failures := map[string]func(*http.Request) (*http.Response, error){
		"refused":     status(http.StatusNotFound, `{"message":"Not Found"}`),
		"unreachable": func(*http.Request) (*http.Response, error) { return nil, errors.New("dial failed") },
		"unreadable":  status(http.StatusOK, `{`),
		"unanswered": func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(time.Hour):
				return status(http.StatusNotFound, `{"message":"Not Found"}`)(r)
			}
		},
	}
	for name, tc := range createCases(t) {
		for failure, reply := range failures {
			t.Run(name+"/"+failure, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					request := tc.request
					request.replies = map[string]func(*http.Request) (*http.Response, error){tc.readBack: reply}
					started := time.Now()
					served := serveRecorded(t, request)
					if took := time.Since(started); took > 15*time.Second {
						t.Errorf("the read-back held the request for %v", took)
					}
					if served.response.Code != tc.status || !strings.Contains(served.response.Body.String(), createdPullRequestURL) {
						t.Errorf("replied %d %q, want GitHub's reply to the create", served.response.Code, served.response.Body)
					}
					requireUnverified(t, served, "pull request read-back failed", audit.Served)
				})
			})
		}
	}
}

// A read-back that shows a pull request outside the policy is withheld from
// the workload, and the record still names what GitHub created.
func TestAReadBackOutsideThePolicyIsWithheldAndRecorded(t *testing.T) {
	want := map[string]struct {
		status  int
		reason  string
		outcome audit.Outcome
	}{
		"rest":    {http.StatusForbidden, "pull request base branch not permitted by policy", audit.RefusedPolicy},
		"graphql": {http.StatusBadGateway, "pull request read-back was invalid", audit.UpstreamFailed},
	}
	for name, tc := range createCases(t) {
		t.Run(name, func(t *testing.T) {
			request := tc.request
			request.replies = map[string]func(*http.Request) (*http.Response, error){
				tc.readBack: status(http.StatusOK, tc.readBackWithBase("release"))}
			served := serveRecorded(t, request)
			if served.response.Code != want[name].status || strings.Contains(served.response.Body.String(), createdPullRequestURL) {
				t.Errorf("replied %d %q, want a %d refusal", served.response.Code, served.response.Body, want[name].status)
			}
			requireUnverified(t, served, want[name].reason, want[name].outcome)
		})
	}
}

// requireUnverified checks that served recorded one allowed request whose
// pull request is unverified for reason.
func requireUnverified(t *testing.T, served recordedServe, reason string, outcome audit.Outcome) {
	t.Helper()
	if len(served.events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(served.events))
	}
	e := served.events[0]
	record := eventJSON(t, e)
	if !e.Allowed || e.Outcome != outcome || e.ArtifactURL != "" || e.DenyReason != "" ||
		!strings.Contains(record, `"unverifiedArtifactURL":"`+createdPullRequestURL+`"`) ||
		!strings.Contains(record, `"unverifiedReason":"`+reason+`"`) {
		t.Fatalf("GitHub created %s and the gateway could not verify it, but the record is %s", createdPullRequestURL, record)
	}
}
