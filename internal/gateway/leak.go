package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/audit"
)

// DefaultCredentialLifetime bounds how long the gateway holds a run's
// provider credential when its policy sets no maximum execution duration.
const DefaultCredentialLifetime = 24 * time.Hour

// minWatchedCredential keeps short values, such as placeholders, from
// refusing ordinary text.
const minWatchedCredential = 16

// MaxWatchedCredentials and MaxWatchedCredentialBytes bound what LeakGuard
// holds for one run, across its routes: at most 64 values of at most 8 KiB,
// so 512 KiB a run. 8 KiB is about four times a ChatGPT access token, a JWT
// and the longest credential a harness forwards; API keys, Claude sign-ins
// and GitHub tokens are a few hundred bytes at most. 64 lets a run whose
// sign-in refreshes every half hour keep working for more than a day. A
// run's values expire together, except a JWT that its own exp says has ended
// (expiredFor): it works nowhere, so it makes room. A value the guard cannot
// hold, one too many or too long, is never stored and no value that could
// still work is evicted to make room, since either could let it leak: the run
// is refused from then on everywhere except its forwarding routes.
const (
	MaxWatchedCredentials     = 64
	MaxWatchedCredentialBytes = 8 << 10
)

// expiredFor is how long after its exp the guard still remembers a JWT, for
// clocks that differ and providers that take one a little late.
const expiredFor = time.Hour

// ErrCredentialLeak ends a request body that carries the run's own provider
// credential to a route other than its provider's. A handler that reads the
// body refuses the request with its text.
var ErrCredentialLeak = errors.New("the request body carries this run's own provider credential; " +
	"the gateway sends a provider credential only to its provider")

// LeakGuard wraps a Dispatcher. On a route that forwards a provider's
// credential it remembers every credential the workload sent, in memory only,
// as that provider's, until the run's maximum duration has passed. It refuses
// a request whose URL, headers or body contain one of those credentials on
// every route but its provider's (ADR 0047), and every request of a run that
// presented a credential it could not remember on a route that forwards none.
// It sees only inspected traffic, and cannot recognize an encoded or split
// credential.
type LeakGuard struct {
	routes Dispatcher
	now    func() time.Time
	mu     sync.Mutex
	runs   map[string]*watchedRun
}

type watchedRun struct {
	expires time.Time
	// release forgets the run at expires without waiting for other traffic.
	release *time.Timer
	// providers maps each credential to the provider it was first sent to.
	providers map[string]string
	// unrecorded is set once the run presents a credential the guard cannot
	// hold; it is never cleared while the run is remembered.
	unrecorded bool
}

// NewLeakGuard wraps routes; a nil now uses the wall clock.
func NewLeakGuard(routes Dispatcher, now func() time.Time) *LeakGuard {
	if now == nil {
		now = time.Now
	}
	return &LeakGuard{routes: routes, now: now, runs: map[string]*watchedRun{}}
}

// Allows reports whether the wrapped Dispatcher serves authority.
func (g *LeakGuard) Allows(authority string) bool { return g.routes.Allows(authority) }

// ForwardsCredential reports whether the route serving path on authority
// forwards the harness's own provider credential.
func (g *LeakGuard) ForwardsCredential(authority, requestPath string) bool {
	route, _, ok := g.routes.Select(authority, requestPath)
	return ok && route.ProviderCredential != ""
}

// Upgrades reports whether the route serving path on authority may serve a
// WebSocket there.
func (g *LeakGuard) Upgrades(authority, requestPath string) bool {
	route, _, ok := g.routes.Select(authority, requestPath)
	return ok && route.UpgradePath != "" && route.UpgradePath == requestPath
}

// Watched reports how many credentials the guard holds for an execution.
func (g *LeakGuard) Watched(uid string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run := g.runs[uid]; run != nil && g.now().Before(run.expires) {
		return len(run.providers)
	}
	return 0
}

var unrecordedMessage = fmt.Sprintf("this run presented a provider credential the gateway cannot remember: "+
	"it remembers at most %d different credentials of at most %d bytes for one run, so it refuses the run's "+
	"other requests; stop and resume the session, or start a new run", MaxWatchedCredentials, MaxWatchedCredentialBytes)

// observed is what observe found among a forwarding route's credentials.
type observed int

const (
	recorded observed = iota
	// unrecordable: a credential past the bounds, which was not stored.
	unrecordable
	// otherProvider: a credential already remembered for another provider.
	otherProvider
)

func (g *LeakGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	identity, ok := IdentityFromContext(r.Context())
	if !ok {
		g.routes.ServeHTTP(w, r)
		return
	}
	// A credential belongs to the provider it was first sent to, so another
	// provider's routes refuse it, and so do the same host's other routes,
	// such as a pull request on api.github.com beside Copilot's account
	// routes.
	route, key, _ := g.routes.Select(r.Host, r.URL.Path)
	provider := route.ProviderCredential
	refuseLeak := func() {
		const why = " carries this run's own provider credential; the gateway sends a provider credential only to its provider"
		refuse(w, r, route, key, "credential_leak_denied", "the request to "+key+why, "the request to "+r.Host+why)
	}
	unrecorded, secrets := g.secrets(identity.Execution.UID, provider)
	if unrecorded && provider == "" {
		refuse(w, r, route, key, "credential_limit_reached", unrecordedMessage, unrecordedMessage)
		return
	}
	if containsAny(r.URL.String(), secrets) || headersContain(r.Header, secrets) {
		refuseLeak()
		return
	}
	if provider != "" {
		switch g.observe(identity, provider, r.Header) {
		case unrecordable:
			refuse(w, r, route, key, "credential_limit_reached", unrecordedMessage, unrecordedMessage)
			return
		case otherProvider:
			refuseLeak()
			return
		}
	}
	if len(secrets) > 0 && r.Body != nil && r.Body != http.NoBody {
		r.Body = newLeakReader(r.Body, secrets)
	}
	if provider != "" {
		r = r.WithContext(context.WithValue(r.Context(), leakGuardKey{}, g))
	}
	g.routes.ServeHTTP(w, r)
}

type leakGuardKey struct{}

// CarriesCredential reports whether body or one of texts contains a credential
// that the guard remembers for ctx's run, whichever provider it belongs to. A
// handler asks this where a request to the credential's own provider can reach
// another person.
func CarriesCredential(ctx context.Context, body []byte, texts ...string) bool {
	guard, _ := ctx.Value(leakGuardKey{}).(*LeakGuard)
	identity, ok := IdentityFromContext(ctx)
	if guard == nil || !ok {
		return false
	}
	_, secrets := guard.secrets(identity.Execution.UID, "")
	return slices.ContainsFunc(secrets, func(secret []byte) bool {
		return bytes.Contains(body, secret) ||
			slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, string(secret)) })
	})
}

// refuse records reason and writes message for a LeakGuard refusal on route.
// Neither names a credential, the URL or a header.
func refuse(w http.ResponseWriter, r *http.Request, route Route, key, code, reason, message string) {
	ctx := context.WithValue(r.Context(), routeContextKey{}, route)
	e := AuditEvent(ctx, key)
	e.DenyReason, e.Outcome = reason, audit.RefusedPolicy
	Record(ctx, route.AuditLogger, e)
	writeDenial(w, http.StatusForbidden, "permission_error", code, message)
}

// forwardedCredentials returns every credential value a forwarding route
// sends upstream: each X-Api-Key value and each Authorization value without
// its scheme, such as Bearer.
func forwardedCredentials(header http.Header) []string {
	var out []string
	for _, value := range header.Values("X-Api-Key") {
		out = append(out, strings.TrimSpace(value))
	}
	for _, value := range header.Values("Authorization") {
		value = strings.TrimSpace(value)
		if _, credential, ok := strings.Cut(value, " "); ok {
			value = strings.TrimSpace(credential)
		}
		out = append(out, value)
	}
	return slices.DeleteFunc(out, func(c string) bool { return len(c) < minWatchedCredential })
}

// observe remembers each credential in header for provider. When one is
// already remembered for another provider it stores none and reports
// otherProvider, so a value stays with the first provider it was sent to.
// When one cannot be held it stores none past the bounds, marks the run
// unrecorded and reports unrecordable.
func (g *LeakGuard) observe(identity *ExecutionGrant, provider string, header http.Header) observed {
	credentials := forwardedCredentials(header)
	if len(credentials) == 0 {
		return recorded
	}
	lifetime := identity.Policy.Spec.MaxExecutionDuration.Duration
	if lifetime <= 0 {
		lifetime = DefaultCredentialLifetime
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for uid, run := range g.runs {
		if !now.Before(run.expires) {
			run.release.Stop()
			delete(g.runs, uid)
		}
	}
	uid := identity.Execution.UID
	run := g.runs[uid]
	if run == nil {
		run = &watchedRun{providers: map[string]string{}}
		run.release = time.AfterFunc(lifetime, func() { g.forget(uid, run) })
		g.runs[uid] = run
	} else {
		run.release.Reset(lifetime)
	}
	run.expires = now.Add(lifetime)
	for _, credential := range credentials {
		if owner, known := run.providers[credential]; known && owner != provider {
			return otherProvider
		}
	}
	if len(run.providers)+len(credentials) > MaxWatchedCredentials {
		maps.DeleteFunc(run.providers, func(credential, _ string) bool { return ended(credential, now) })
	}
	outcome := recorded
	for _, credential := range credentials {
		if _, known := run.providers[credential]; !known &&
			(len(credential) > MaxWatchedCredentialBytes || len(run.providers) >= MaxWatchedCredentials) {
			outcome = unrecordable
			continue
		}
		run.providers[credential] = provider
	}
	if outcome == unrecordable {
		run.unrecorded = true
	}
	return outcome
}

// ended reports whether credential is a JWT that stopped working more than
// expiredFor ago, by its own exp. The provider signed that claim, so a value
// with another exp is another value. Anything else, such as an opaque token,
// hasn't ended as far as the guard can tell.
func ended(credential string, now time.Time) bool {
	parts := strings.Split(credential, ".")
	if len(parts) != 3 || parts[2] == "" {
		return false
	}
	claims, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claim struct {
		Exp *int64 `json:"exp"`
	}
	return json.Unmarshal(claims, &claim) == nil && claim.Exp != nil && *claim.Exp > 0 &&
		now.Add(-expiredFor).Unix() > *claim.Exp
}

// forget releases run once it has expired, whether or not the gateway sees
// more traffic.
func (g *LeakGuard) forget(uid string, run *watchedRun) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs[uid] == run && !g.now().Before(run.expires) {
		delete(g.runs, uid)
	}
}

// secrets reports whether the execution presented a credential the guard
// could not hold, and returns its credentials that belong to a provider other
// than provider: every one on a route that forwards none.
func (g *LeakGuard) secrets(uid, provider string) (bool, [][]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	run := g.runs[uid]
	if run == nil || !g.now().Before(run.expires) {
		return false, nil
	}
	var out [][]byte
	for credential, owner := range run.providers {
		if owner != provider {
			out = append(out, []byte(credential))
		}
	}
	return run.unrecorded, out
}

func headersContain(header http.Header, secrets [][]byte) bool {
	for _, values := range header {
		for _, value := range values {
			if containsAny(value, secrets) {
				return true
			}
		}
	}
	return false
}

func containsAny(text string, secrets [][]byte) bool {
	for _, secret := range secrets {
		if strings.Contains(text, string(secret)) {
			return true
		}
	}
	return false
}

// leakReader forwards a body while holding back the last len(longest)-1
// bytes, so a complete credential is never released before it is checked.
type leakReader struct {
	src      io.ReadCloser
	secrets  [][]byte
	hold     int
	pending  []byte
	released []byte
	err      error
}

func newLeakReader(src io.ReadCloser, secrets [][]byte) *leakReader {
	hold := 0
	for _, secret := range secrets {
		hold = max(hold, len(secret)-1)
	}
	return &leakReader{src: src, secrets: secrets, hold: hold}
}

func (l *leakReader) Read(p []byte) (int, error) {
	for len(l.released) == 0 {
		if l.err != nil {
			if errors.Is(l.err, io.EOF) && len(l.pending) > 0 {
				l.released, l.pending = l.pending, nil
				break
			}
			return 0, l.err
		}
		chunk := make([]byte, 32<<10)
		n, err := l.src.Read(chunk)
		l.pending = append(l.pending, chunk[:n]...)
		for _, secret := range l.secrets {
			if bytes.Contains(l.pending, secret) {
				l.pending, l.err = nil, ErrCredentialLeak
				return 0, l.err
			}
		}
		if err != nil {
			l.err = err
			continue
		}
		if release := len(l.pending) - l.hold; release > 0 {
			l.released = append(l.released, l.pending[:release]...)
			l.pending = append([]byte(nil), l.pending[release:]...)
		}
	}
	n := copy(p, l.released)
	l.released = l.released[n:]
	return n, nil
}

func (l *leakReader) Close() error { return l.src.Close() }
