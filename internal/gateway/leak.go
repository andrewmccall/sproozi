package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
// run's values expire together, never one at a time. A value the guard
// cannot hold, one too many or too long, is never stored and nothing is
// evicted to make room, since either could let a value leak: the run is
// refused from then on everywhere except its forwarding routes.
const (
	MaxWatchedCredentials     = 64
	MaxWatchedCredentialBytes = 8 << 10
)

// ErrCredentialLeak ends a request body that carries the run's own provider
// credential to a route other than the one it was sent to.
var ErrCredentialLeak = errors.New("request carries the run's provider credential")

// LeakGuard wraps a Dispatcher. On a ProviderCredential route it remembers
// every credential the workload sent, in memory only, until the run's maximum
// duration has passed. On every other route it refuses a request whose URL,
// headers or body contain one of those credentials (ADR 0047), and every
// request of a run that presented a credential it could not remember. It sees
// only inspected traffic, and cannot recognize an encoded or split credential.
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
	// authorities maps each credential to the route it was sent to.
	authorities map[string]string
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
	return ok && route.ProviderCredential
}

// Watched reports how many credentials the guard holds for an execution.
func (g *LeakGuard) Watched(uid string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run := g.runs[uid]; run != nil && g.now().Before(run.expires) {
		return len(run.authorities)
	}
	return 0
}

var unrecordedMessage = fmt.Sprintf("this run presented a provider credential the gateway cannot remember: "+
	"it remembers at most %d different credentials of at most %d bytes for one run, so it refuses the run's "+
	"other requests; start a new run", MaxWatchedCredentials, MaxWatchedCredentialBytes)

func (g *LeakGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	identity, ok := IdentityFromContext(r.Context())
	if !ok {
		g.routes.ServeHTTP(w, r)
		return
	}
	// A credential belongs to the route it was sent to, so the same host's
	// other routes, such as a pull request on api.github.com, refuse it.
	route, key, _ := g.routes.Select(r.Host, r.URL.Path)
	if route.ProviderCredential {
		if !g.observe(identity, key, r.Header) {
			refuse(w, r, route, key, "credential_limit_reached", unrecordedMessage, unrecordedMessage)
			return
		}
		g.routes.ServeHTTP(w, r)
		return
	}
	unrecorded, secrets := g.secrets(identity.Execution.UID, key)
	if unrecorded {
		refuse(w, r, route, key, "credential_limit_reached", unrecordedMessage, unrecordedMessage)
		return
	}
	if len(secrets) == 0 {
		g.routes.ServeHTTP(w, r)
		return
	}
	if containsAny(r.URL.String(), secrets) || headersContain(r.Header, secrets) {
		const why = " carries this run's own provider credential; the gateway sends a provider credential only to its provider"
		refuse(w, r, route, key, "credential_leak_denied", "the request to "+key+why, "the request to "+r.Host+why)
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = newLeakReader(r.Body, secrets)
	}
	g.routes.ServeHTTP(w, r)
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

// observe remembers each credential in header for authority. It reports
// false when one cannot be held, storing none past the bounds, and marks the
// run unrecorded.
func (g *LeakGuard) observe(identity *ExecutionGrant, authority string, header http.Header) bool {
	credentials := forwardedCredentials(header)
	if len(credentials) == 0 {
		return true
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
		run = &watchedRun{authorities: map[string]string{}}
		run.release = time.AfterFunc(lifetime, func() { g.forget(uid, run) })
		g.runs[uid] = run
	} else {
		run.release.Reset(lifetime)
	}
	run.expires = now.Add(lifetime)
	recorded := true
	for _, credential := range credentials {
		if _, known := run.authorities[credential]; !known &&
			(len(credential) > MaxWatchedCredentialBytes || len(run.authorities) >= MaxWatchedCredentials) {
			recorded = false
			continue
		}
		run.authorities[credential] = authority
	}
	if !recorded {
		run.unrecorded = true
	}
	return recorded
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
// could not hold, and returns its credentials that belong to other routes.
func (g *LeakGuard) secrets(uid, authority string) (bool, [][]byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	run := g.runs[uid]
	if run == nil || !g.now().Before(run.expires) {
		return false, nil
	}
	var out [][]byte
	for credential, owner := range run.authorities {
		if owner != authority {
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
