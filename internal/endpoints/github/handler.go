/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package githubgateway is a minimal git smart HTTP proxy that enforces
// AgentPolicy repository and branch constraints, injects GitHub App credentials,
// and logs every allow/deny decision. No actions are performed on the agent's
// behalf — the agent uses standard git operations and the GitHub REST/GraphQL
// APIs through this proxy to do its own work.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

const (
	uploadPackEndpoint = "git-upload-pack"
)

const (
	receivePackEndpoint = "git-receive-pack"
)

// The handler serves git smart HTTP and the REST/GraphQL API authorities.
const (
	GitAuthority = "github.com:443"
	APIAuthority = "api.github.com:443"
)

// HandlerConfig holds all dependencies for Handler.
type HandlerConfig struct {
	// TokenProvider provides GitHub App installation tokens.
	TokenProvider TokenProvider

	// AuditLogger writes structured audit events for every decision.
	AuditLogger audit.Writer

	// GitBaseURL is the upstream for git smart HTTP (e.g. "https://github.com").
	GitBaseURL string

	// APIBaseURL is the upstream for GitHub REST API (e.g. "https://api.github.com").
	APIBaseURL string

	// HTTPClient is the HTTP client used to forward requests upstream.
	HTTPClient *http.Client
}

// Handler is the HTTP handler for the capability proxy.
type Handler struct {
	// Config holds all dependencies and configuration.
	Config HandlerConfig
}

// ServeHTTP dispatches the request to a git or REST API handler after
// authenticating the run and checking policy constraints.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	e := audit.Event{Timestamp: time.Now().UTC(), Operation: r.Method + " " + r.URL.Path}

	identity, ok := gateway.IdentityFromContext(ctx)
	if !ok {
		h.deny(r.Context(), w, e, http.StatusUnauthorized, "gateway identity required")
		return
	}
	e = gateway.AuditEvent(ctx, r.Method+" "+r.URL.Path)
	e.Service = "github"

	// Route to the appropriate operation handler.
	switch {
	case isGitPath(r.URL.Path):
		h.handleGit(w, r, e, identity)
	case isPRCreate(r):
		h.handlePRCreate(w, r, e, identity)
	case isGraphQL(r):
		h.handleGraphQL(w, r, e, identity)
	default:
		e.Outcome = audit.RefusedRequest
		h.deny(r.Context(), w, e, http.StatusForbidden, "operation not permitted")
	}
}

// isGitPath reports whether path is a git smart HTTP endpoint.
func isGitPath(path string) bool {
	return gitEndpoint(path) != ""
}

// isPRCreate reports whether the request is a GitHub REST API PR creation call.
// Only POST /repos/{owner}/{repo}/pulls is permitted.
func isPRCreate(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	return len(parts) == 4 && parts[0] == "repos" && parts[3] == "pulls" && validGitHubRepoPart(parts[1]) && validGitHubRepoPart(parts[2])
}

// parseGitRepo extracts "owner/repo" from a git smart HTTP path such as
// /{owner}/{repo}.git/info/refs or /{owner}/{repo}.git/git-receive-pack.
func parseGitRepo(path string) (string, bool) {
	path = strings.TrimPrefix(path, "/")
	before, _, ok := strings.Cut(path, ".git/")
	if !ok {
		return "", false
	}
	parts := strings.Split(before, "/")
	if len(parts) != 2 || !validGitHubRepoPart(parts[0]) || !validGitHubRepoPart(parts[1]) {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

// gitEndpoint accepts only the smart-HTTP paths used by ordinary git. A
// repository-looking prefix is not sufficient: forwarding arbitrary paths
// under an allowed repository would turn this boundary into a generic
// GitHub-credential proxy.
func gitEndpoint(path string) string {
	const suffix = ".git/"
	_, after, ok := strings.Cut(path, suffix)
	if !ok {
		return ""
	}
	switch endpoint := after; endpoint {
	case "info/refs", uploadPackEndpoint, receivePackEndpoint:
		return endpoint
	default:
		return ""
	}
}

func validGitHubRepoPart(value string) bool {
	if value == "" || len(value) > 100 || value == "." || value == ".." {
		return false
	}
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

// parseAPIRepo extracts "owner/repo" from a REST API path such as
// /repos/{owner}/{repo}/pulls.
func parseAPIRepo(path string) (string, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "repos" || !validGitHubRepoPart(parts[1]) || !validGitHubRepoPart(parts[2]) {
		return "", false
	}
	return parts[1] + "/" + parts[2], true
}

// handleGit validates and proxies git smart HTTP requests.
func (h *Handler) handleGit(w http.ResponseWriter, r *http.Request, e audit.Event, identity *gateway.ExecutionGrant) {
	ctx := r.Context()

	repo, ok := parseGitRepo(r.URL.Path)
	if !ok {
		h.deny(r.Context(), w, e, http.StatusBadRequest, "invalid git URL")
		return
	}

	e.Resource = repo
	if !slices.Contains(identity.Policy.Spec.GitHubPullRequest.Repositories, repo) {
		h.deny(r.Context(), w, e, http.StatusForbidden, "repository not permitted by policy")
		return
	}
	endpoint := gitEndpoint(r.URL.Path)
	switch endpoint {
	case "info/refs":
		query := r.URL.Query()
		service := query.Get("service")
		if r.Method != http.MethodGet || len(query) != 1 || (service != uploadPackEndpoint && service != receivePackEndpoint) {
			e.Outcome = audit.RefusedRequest
			h.deny(r.Context(), w, e, http.StatusForbidden, "git discovery request is not permitted")
			return
		}
		// Discovery is a read: it sends no body, whatever the workload sent.
		r.Body, r.ContentLength = http.NoBody, 0
	case uploadPackEndpoint, receivePackEndpoint:
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			e.Outcome = audit.RefusedRequest
			h.deny(r.Context(), w, e, http.StatusForbidden, "git service request is not permitted")
			return
		}
	}

	// For push operations, parse the complete bounded command section and allow
	// exactly one creation in this immutable run's branch namespace.
	if endpoint == receivePackEndpoint {
		inspectedBody, err := inspectReceivePack(r.Body, identity.Execution.UID)
		r.Body = inspectedBody
		if err != nil {
			h.deny(r.Context(), w, e, http.StatusForbidden, "push not permitted: "+err.Error())
			return
		}
	}

	ghToken, err := h.Config.TokenProvider.Token(ctx)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusInternalServerError, "failed to obtain GitHub credentials")
		return
	}

	upstream := h.Config.GitBaseURL + r.URL.RequestURI()
	h.forward(w, r, e, upstream, "basic", ghToken)
}

// handlePRCreate validates and proxies a POST /repos/{owner}/{repo}/pulls request.
func (h *Handler) handlePRCreate(w http.ResponseWriter, r *http.Request, e audit.Event, identity *gateway.ExecutionGrant) {
	ctx := r.Context()

	repo, ok := parseAPIRepo(r.URL.Path)
	if !ok {
		h.deny(r.Context(), w, e, http.StatusBadRequest, "invalid repository path")
		return
	}

	e.Resource = repo
	if !slices.Contains(identity.Policy.Spec.GitHubPullRequest.Repositories, repo) {
		h.deny(r.Context(), w, e, http.StatusForbidden, "repository not permitted by policy")
		return
	}
	// Query parameters are not part of pull request creation, and forwarding
	// them would pass sandbox input that no check has read.
	if r.URL.RawQuery != "" {
		e.Outcome = audit.RefusedRequest
		h.deny(r.Context(), w, e, http.StatusForbidden, "pull request query parameters are not permitted")
		return
	}
	// Validate requested head/base before contacting GitHub. A denied request
	// must not create an out-of-scope PR and only be rejected after read-back.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPRCreateBody+1))
	if err != nil || len(body) == 0 || len(body) > maxPRCreateBody {
		h.deny(r.Context(), w, e, http.StatusBadRequest, "pull request body is invalid")
		return
	}
	requested, err := decodePRCreate(body)
	if err != nil || !runOwnedBranch(requested.Head, identity.Execution.UID) ||
		!policyBranch(requested.Base, identity.Policy.Spec.GitHubPullRequest.AllowedBaseBranches) {
		h.deny(r.Context(), w, e, http.StatusForbidden, "pull request head or base is not permitted by policy")
		return
	}
	// Forward only the validated values, as the GraphQL path does. GitHub must
	// not read a field, case variant or duplicate key that the gateway did not.
	payload, err := json.Marshal(requested)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusBadRequest, "pull request body is invalid")
		return
	}
	forwarded := r.Clone(ctx)
	forwarded.Body = io.NopCloser(bytes.NewReader(payload))
	forwarded.ContentLength = int64(len(payload))

	ghToken, err := h.Config.TokenProvider.Token(ctx)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusInternalServerError, "failed to obtain GitHub credentials")
		return
	}

	upstream, err := url.JoinPath(h.Config.APIBaseURL, r.URL.Path)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusInternalServerError, "failed to build upstream URL")
		return
	}
	h.forwardPRCreate(w, forwarded, e, upstream, ghToken, identity, repo)
}

// maxPRCreateBody bounds a pull request creation body. GitHub limits the
// description to 65536 characters, which UTF-8 and JSON escaping can expand.
const maxPRCreateBody = 1 << 20

// prCreateRequest holds the only pull request creation fields the gateway
// forwards. GitHub reads other fields, such as head_repo and issue, that would
// change what the request creates.
type prCreateRequest struct {
	Title               *string `json:"title,omitempty"`
	Body                *string `json:"body,omitempty"`
	Head                string  `json:"head"`
	Base                string  `json:"base"`
	Draft               *bool   `json:"draft,omitempty"`
	MaintainerCanModify *bool   `json:"maintainer_can_modify,omitempty"`
}

// decodePRCreate parses a pull request creation body with exact, unique keys.
// encoding/json matches field names regardless of case and keeps the last
// duplicate, so a struct decode alone could validate a different head or base
// from the one GitHub reads.
func decodePRCreate(body []byte) (prCreateRequest, error) {
	var request prCreateRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return request, fmt.Errorf("pull request body must be an object")
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return request, fmt.Errorf("pull request body has an invalid or duplicate key")
		}
		seen[key] = true
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return request, fmt.Errorf("invalid pull request body")
		}
		var value *string
		switch key {
		case titleField:
			request.Title, err = prString(raw)
		case bodyField:
			request.Body, err = prString(raw)
		case "head":
			if value, err = prString(raw); err == nil {
				request.Head = *value
			}
		case "base":
			if value, err = prString(raw); err == nil {
				request.Base = *value
			}
		case draftField:
			request.Draft, err = prBool(raw)
		case "maintainer_can_modify":
			request.MaintainerCanModify, err = prBool(raw)
		default:
			return request, fmt.Errorf("pull request field is not permitted")
		}
		if err != nil {
			return request, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return request, fmt.Errorf("invalid pull request body")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return request, fmt.Errorf("pull request body has trailing data")
	}
	if request.Head == "" || request.Base == "" {
		return request, fmt.Errorf("pull request head and base are required")
	}
	return request, nil
}

func prString(raw json.RawMessage) (*string, error) {
	var value string
	if !bytes.HasPrefix(raw, []byte(`"`)) || json.Unmarshal(raw, &value) != nil {
		return nil, fmt.Errorf("pull request field must be a string")
	}
	return &value, nil
}

func prBool(raw json.RawMessage) (*bool, error) {
	var value bool
	if (string(raw) != "true" && string(raw) != "false") || json.Unmarshal(raw, &value) != nil {
		return nil, fmt.Errorf("pull request field must be a boolean")
	}
	return &value, nil
}

type upstreamPullRequest struct {
	Number  int64  `json:"number"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

func (h *Handler) forwardPRCreate(w http.ResponseWriter, r *http.Request, e audit.Event, upstreamURL, token string, identity *gateway.ExecutionGrant, repo string) {
	if !h.charge(w, r, e) {
		return
	}
	response, body, err := h.sendCreate(r, upstreamURL, token)
	if response == nil {
		h.denyFailure(r.Context(), w, e, err, http.StatusBadGateway, "upstream request failed")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if err != nil {
			h.deny(r.Context(), w, e, http.StatusBadGateway, "could not read upstream response")
			return
		}
		h.copyResponse(w, response, body)
		h.auditAllowed(r.Context(), e, response.StatusCode)
		return
	}
	// GitHub has created a pull request: from here the record allows the
	// request, and says when the gateway could not verify what was created.
	e.UpstreamStatus = response.StatusCode
	var created upstreamPullRequest
	if err != nil || json.Unmarshal(body, &created) != nil || created.Number <= 0 {
		h.withholdCreated(r.Context(), w, e, http.StatusBadGateway, created.HTMLURL, "upstream pull request response was invalid")
		return
	}
	verified, err := h.readBackPR(r.Context(), token, repo, created.Number)
	if err != nil {
		h.relayUnverified(r.Context(), w, e, response, body, created.HTMLURL)
		return
	}
	expectedURL := fmt.Sprintf("https://github.com/%s/pull/%d", repo, created.Number)
	if verified.Number != created.Number || verified.HTMLURL != expectedURL || verified.Head.Ref == "" || !graphqlHexSHA.MatchString(verified.Head.SHA) || verified.Base.Ref == "" || verified.Base.Repo.FullName != repo {
		h.withholdCreated(r.Context(), w, e, http.StatusBadGateway, created.HTMLURL, "pull request read-back was invalid")
		return
	}
	if !policyBranch(verified.Base.Ref, identity.Policy.Spec.GitHubPullRequest.AllowedBaseBranches) {
		h.withholdCreated(r.Context(), w, e, http.StatusForbidden, created.HTMLURL, "pull request base branch not permitted by policy")
		return
	}
	if !runOwnedBranch(verified.Head.Ref, identity.Execution.UID) {
		h.withholdCreated(r.Context(), w, e, http.StatusForbidden, created.HTMLURL, "pull request head branch is not owned by this run")
		return
	}
	e.ArtifactURL = verified.HTMLURL
	h.copyResponse(w, response, body)
	h.auditAllowed(r.Context(), e, response.StatusCode)
}

// A create and its read-back do not depend on the workload's connection, so
// each has its own bound.
const (
	createTimeout   = time.Minute
	readBackTimeout = 15 * time.Second
)

// sendCreate sends a pull request create and reads GitHub's reply. GitHub may
// act on a create as soon as it is sent, so a workload that leaves after that
// does not cancel it; for one that has already left, nothing is sent. The
// response is nil when GitHub did not answer. With a response, err says that
// its body could not be read.
func (h *Handler) sendCreate(r *http.Request, upstreamURL, token string) (*http.Response, []byte, error) {
	if err := r.Context().Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), createTimeout)
	defer cancel()
	response, err := h.doUpstream(r.WithContext(ctx), upstreamURL, token)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxCreateReply+1))
	if err == nil && len(body) > maxCreateReply {
		err = fmt.Errorf("upstream response is too large")
	}
	return response, body, err
}

// maxCreateReply bounds GitHub's reply to a pull request create.
const maxCreateReply = 1 << 20

// readBackPR reads the pull request GitHub created, for the checks that it is
// the one the policy allowed. An error means that the gateway could not read
// it, not that it is wrong.
func (h *Handler) readBackPR(ctx context.Context, token, repo string, number int64) (upstreamPullRequest, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readBackTimeout)
	defer cancel()
	var verified upstreamPullRequest
	readbackURL, err := url.JoinPath(h.Config.APIBaseURL, "repos", repo, "pulls", fmt.Sprint(number))
	if err != nil {
		return verified, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, readbackURL, nil)
	if err != nil {
		return verified, err
	}
	response, err := h.doUpstream(request, readbackURL, token)
	if err != nil {
		return verified, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return verified, fmt.Errorf("pull request read-back was answered %d", response.StatusCode)
	}
	return verified, json.NewDecoder(io.LimitReader(response.Body, maxCreateReply)).Decode(&verified)
}

// relayUnverified answers with GitHub's reply to a create whose pull request,
// artifact, the gateway could not read back, and records it as unverified.
func (h *Handler) relayUnverified(ctx context.Context, w http.ResponseWriter, e audit.Event, response *http.Response, body []byte, artifact string) {
	e.UnverifiedArtifactURL, e.UnverifiedReason = artifact, "pull request read-back failed"
	h.copyResponse(w, response, body)
	h.auditAllowed(ctx, e, response.StatusCode)
}

// withholdCreated answers status and reason in place of GitHub's reply to a
// create whose pull request, artifact, failed the gateway's checks. GitHub
// has created it all the same, so the record allows the request.
func (h *Handler) withholdCreated(ctx context.Context, w http.ResponseWriter, e audit.Event, status int, artifact, reason string) {
	e.Allowed, e.Outcome = true, gateway.RefusalOutcome(status)
	e.UnverifiedArtifactURL, e.UnverifiedReason = artifact, reason
	gateway.Record(ctx, h.Config.AuditLogger, e)
	http.Error(w, reason, status)
}

func runOwnedBranch(branch, runUID string) bool {
	return runUID != "" && strings.HasPrefix(branch, runHeadBranchPrefix(runUID)) && validRefName("refs/heads/"+branch)
}

func runHeadBranchPrefix(runUID string) string { return "sproozi/" + runUID + "/" }

func policyBranch(branch string, allowed []string) bool {
	return validRefName("refs/heads/"+branch) && slices.Contains(allowed, branch)
}

func (h *Handler) doUpstream(r *http.Request, upstreamURL, token string) (*http.Response, error) {
	upstream, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, r.Body)
	if err != nil {
		return nil, err
	}
	copySafeHeaders(upstream.Header, r.Header)
	upstream.Header.Set("Authorization", "Bearer "+token)
	return h.doHTTP(upstream)
}

// doHTTP makes redirects an explicit, policy-checked operation. A default
// http.Client follows Location responses and could otherwise carry the
// injected provider credential to an untrusted host.
func (h *Handler) doHTTP(request *http.Request) (*http.Response, error) {
	if h.Config.HTTPClient == nil {
		return nil, fmt.Errorf("upstream HTTP client is unavailable")
	}
	client := *h.Config.HTTPClient
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(request)
}

// charge spends the one unit a workload request costs, after every check that
// can refuse it and before its first upstream request. The requests the
// gateway makes for its own checks, a GraphQL create's repository resolve and
// a pull request's read-back, are not charged, so nothing can fail for budget
// after a write (ADR 0088). It reports whether the request may go upstream,
// and refuses it otherwise.
func (h *Handler) charge(w http.ResponseWriter, r *http.Request, e audit.Event) bool {
	err := gateway.Spend(r.Context())
	if err == nil {
		return true
	}
	gateway.RefuseText(r.Context(), w, h.Config.AuditLogger, e, gateway.BudgetRefusal(api.CapabilityGitHubPullRequest, err,
		gateway.Refusal{Status: http.StatusForbidden, Message: err.Error()}))
	return false
}

func copySafeHeaders(dst, src http.Header) {
	for key, values := range src {
		switch strings.ToLower(key) {
		case "authorization", "proxy-authorization", "cookie", "host", "forwarded", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-forwarded-port":
			continue
		case "connection", "keep-alive", "proxy-authenticate", "proxy-connection", "te", "trailer", "transfer-encoding", "upgrade":
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func (h *Handler) copyResponse(w http.ResponseWriter, response *http.Response, body []byte) {
	for k, vv := range response.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(body)
}
func (h *Handler) auditAllowed(ctx context.Context, e audit.Event, status int) {
	e.Allowed, e.Outcome = true, audit.Served
	e.UpstreamStatus = status
	gateway.Record(ctx, h.Config.AuditLogger, e)
}

// forward proxies the request to upstreamURL, injecting GitHub App credentials
// and stripping any credential the sandbox supplied. authStyle is "basic" for
// git smart HTTP or "bearer" for the REST API.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, e audit.Event, upstreamURL, authStyle, token string) {
	upstream, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, r.Body)
	if err != nil {
		h.deny(r.Context(), w, e, http.StatusInternalServerError, "failed to build upstream request")
		return
	}
	upstream.ContentLength = r.ContentLength

	// Copy only non-credential, non-hop-by-hop headers. The request token is
	// authentication for this gateway, never authority for the provider.
	copySafeHeaders(upstream.Header, r.Header)

	// Inject GitHub App credentials.
	switch authStyle {
	case "basic":
		upstream.SetBasicAuth("x-access-token", token)
	default:
		upstream.Header.Set("Authorization", "Bearer "+token)
	}

	if !h.charge(w, r, e) {
		return
	}
	resp, err := h.doHTTP(upstream)
	if err != nil {
		h.denyFailure(r.Context(), w, e, err, http.StatusBadGateway, "upstream request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)

	e.Allowed, e.Outcome = true, audit.Served
	e.UpstreamStatus = resp.StatusCode
	gateway.Record(r.Context(), h.Config.AuditLogger, e)
}

// denyFailure refuses a request whose upstream call failed with err, with
// status and reason and the outcome gateway.FailureOutcome gives err, such as
// cancelled for a workload that left. A nil err is a reply that failed its
// checks, refused with status and reason.
func (h *Handler) denyFailure(ctx context.Context, w http.ResponseWriter, e audit.Event, err error, status int, reason string) {
	if err == nil {
		h.deny(ctx, w, e, status, reason)
		return
	}
	gateway.RefuseText(ctx, w, h.Config.AuditLogger, e, gateway.UpstreamRefusal(api.CapabilityGitHubPullRequest, err,
		gateway.Refusal{Status: status, Message: reason}))
}

// deny writes a plain-text HTTP error and logs a denied audit event.
func (h *Handler) deny(ctx context.Context, w http.ResponseWriter, e audit.Event, status int, reason string) {
	e.Allowed = false
	e.DenyReason = reason
	if e.Outcome == "" {
		e.Outcome = gateway.RefusalOutcome(status)
	}
	gateway.Record(ctx, h.Config.AuditLogger, e)
	http.Error(w, reason, status)
}
