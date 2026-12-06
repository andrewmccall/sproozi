package github_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/audit"
)

// A pull request create is one workload request and costs one unit; the
// gateway's own repository resolve and read-back are not charged. With one
// unit left, the create is answered with its result, never created upstream
// and then refused.
func TestAPullRequestCreatedWithTheLastUnitIsAnsweredWithItsResult(t *testing.T) {
	graphQLCreate, err := json.Marshal(map[string]any{
		"query": `mutation PullRequestCreate($input: CreatePullRequestInput!) { createPullRequest(input: $input) { pullRequest { id url } } }`,
		"variables": map[string]any{"input": map[string]any{"baseRefName": "main", "headRefName": "sproozi/run-abc-uid/a",
			"repositoryId": "R_fixture", "title": "fixture change"}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		target, body string
		status       int
	}{
		"rest": {target: "https://api.github.com/repos/andrewmccall/home-ops/pulls",
			body: `{"title":"t","head":"sproozi/run-abc-uid/a","base":"main"}`, status: http.StatusCreated},
		"graphql": {target: "https://api.github.com/graphql", body: string(graphQLCreate), status: http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			served := serveRecorded(t, recordedCase{method: http.MethodPost, target: tc.target, body: tc.body, units: 1})
			if served.response.Code != tc.status || served.after != "used=1 reserved=0 cost=0" {
				t.Fatalf("create with one unit left answered %d %q, ledger %s, upstream %v",
					served.response.Code, served.response.Body.String(), served.after, served.calls)
			}
		})
	}
}

// A GraphQL create whose budget is spent is refused as a budget refusal
// before the gateway resolves the repository: no upstream request, and the
// reply names the budget, not the policy.
func TestAGraphQLCreateWithASpentBudgetIsRefusedBeforeTheResolve(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"query": `mutation PullRequestCreate($input: CreatePullRequestInput!) { createPullRequest(input: $input) { pullRequest { id url } } }`,
		"variables": map[string]any{"input": map[string]any{"baseRefName": "main", "headRefName": "sproozi/run-abc-uid/a",
			"repositoryId": "R_fixture", "title": "fixture change"}}})
	if err != nil {
		t.Fatal(err)
	}
	served := serveRecorded(t, recordedCase{method: http.MethodPost, target: "https://api.github.com/graphql",
		body: string(body), units: 1, spent: 1})
	reply := served.response.Body.String()
	if served.response.Code != http.StatusForbidden || strings.Contains(reply, "policy") || !strings.Contains(reply, "budget") {
		t.Fatalf("spent budget answered %d %q", served.response.Code, reply)
	}
	if len(served.calls) != 0 {
		t.Fatalf("spent budget sent upstream %v", served.calls)
	}
	if len(served.events) != 1 || served.events[0].Outcome != audit.RefusedBudget {
		t.Fatalf("spent budget recorded %+v", served.events)
	}
}
