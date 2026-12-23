package remote

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/work"
)

func recorded() Executor {
	return Executor{Selection: Selection{Kubeconfig: []string{"/fixture/kubeconfig"}, Context: DefaultContext, Namespace: testNamespace},
		Name: testExecutor, Harness: "codex", MaxCheckpointBytes: 8 << 20}
}

func TestClientConnectsLazilyAndAgainAfterTransportFailures(t *testing.T) {
	s := startExecutor(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(s.caPEM)
	reachable := true
	opens := 0
	c, err := NewClient(recorded())
	if err != nil {
		t.Fatal(err)
	}
	c.open = func(_ context.Context, e Executor) (*profile.Client, time.Time, error) {
		opens++
		if !reachable {
			return nil, time.Time{}, errors.New("cluster unreachable")
		}
		client, err := testConnect(s, roots, e)
		return client, time.Now().Add(time.Hour), err
	}
	owner := work.ClientFor(c)
	if opens != 0 {
		t.Fatal("client contacted the cluster before use")
	}
	reachable = false
	_, err = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001")
	var remote *profile.RemoteError
	if !errors.As(err, &remote) || remote.Code != profile.CodeUnavailable || !strings.Contains(remote.Transport.Error(), "cluster unreachable") {
		t.Fatalf("unreachable cluster: %v", err)
	}
	reachable = true
	s.status.Store(http.StatusForbidden)
	_, err = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001")
	if !errors.As(err, &remote) || remote.Code != profile.CodeDenied || opens != 2 {
		t.Fatalf("denial: %v after %d opens", err, opens)
	}
	_, _ = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001")
	if opens != 2 {
		t.Fatalf("an executor's own answer dropped the connection: %d opens", opens)
	}
	s.status.Store(http.StatusUnauthorized)
	_, _ = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001")
	_, _ = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001")
	if opens != 3 {
		t.Fatalf("a rejected token did not reconnect: %d opens", opens)
	}
}

func testConnect(s *executorServer, roots *x509.CertPool, e Executor) (*profile.Client, error) {
	return profile.Connect(profile.Connection{Origin: "https://" + testService + "." + testNamespace + ".svc:8443",
		Token: testToken, Roots: roots, MaxCheckpointBytes: e.MaxCheckpointBytes,
		Dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", s.address)
		}})
}

// The executor token is short-lived, so a long-running service connects again,
// minting a new one, shortly before it expires.
func TestClientConnectsAgainBeforeItsTokenExpires(t *testing.T) {
	s := startExecutor(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(s.caPEM)
	c, err := NewClient(recorded())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	opens := 0
	c.open = func(_ context.Context, e Executor) (*profile.Client, time.Time, error) {
		opens++
		client, err := testConnect(s, roots, e)
		return client, now.Add(time.Hour), err
	}
	owner := work.ClientFor(c)
	info := func() { _, _ = owner.Info(t.Context(), "00000000-0000-4000-8000-000000000001") }
	info()
	now = now.Add(50 * time.Minute)
	info()
	if opens != 1 {
		t.Fatalf("connected %d times while the token was fresh", opens)
	}
	now = now.Add(6 * time.Minute) // Within renewBefore of expiry.
	info()
	if opens != 2 {
		t.Fatalf("connected %d times; want a new connection before the token expires", opens)
	}
}

// A start with no conversation was never sent, so it is refused and ends
// without the cluster, which may be gone by then.
func TestAStartWithNoConversationNeedsNoCluster(t *testing.T) {
	c, err := NewClient(recorded())
	if err != nil {
		t.Fatal(err)
	}
	c.open = func(context.Context, Executor) (*profile.Client, time.Time, error) {
		t.Error("the cluster was contacted")
		return nil, time.Time{}, errors.New("cluster unreachable")
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	for name, l := range map[string]session.Launch{
		"neither":       {},
		"no thread":     {CheckpointDigest: digest},
		"no checkpoint": {ThreadID: "00000000-0000-4000-8000-000000000001"},
	} {
		var refused *session.StartRefused
		if _, err = c.Inspect(t.Context(), l); !errors.As(err, &refused) {
			t.Errorf("%s: inspect: %v", name, err)
		}
		if err = c.AbortPreparation(t.Context(), l); err != nil {
			t.Errorf("%s: abort-preparation: %v", name, err)
		}
	}
}

func TestClientNeedsACompleteRecord(t *testing.T) {
	e := recorded()
	e.MaxCheckpointBytes = 0
	if _, err := NewClient(e); err == nil {
		t.Fatal("client accepted a record without a checkpoint limit")
	}
}

// A stop still waiting for the native turn is the executor's own answer: it
// passes through unchanged, so the coordinator keeps the stop pending, and
// the connection is kept.
func TestClientPassesTurnPendingThrough(t *testing.T) {
	c, err := NewClient(recorded())
	if err != nil {
		t.Fatal(err)
	}
	used, err := profile.Connect(profile.Connection{Origin: "https://executor.invalid", Token: testToken, MaxCheckpointBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	c.current = used
	waiting := &profile.RemoteError{Code: profile.CodeTurnPending, Status: http.StatusServiceUnavailable, Waiting: "the current Codex turn to complete"}
	if got := c.settle(used, waiting); got != error(waiting) || !errors.Is(got, harness.ErrNativeTurnPending) {
		t.Fatalf("turn pending became %v", got)
	}
	if c.current != used {
		t.Fatal("a stop still waiting for the turn dropped the connection")
	}
}

// An administrator can raise or lower the executor's limit after home recorded
// it. Home goes on with the one the executor has now.
func TestConnectTakesAChangedCheckpointLimit(t *testing.T) {
	s := startExecutor(t)
	c, _, _ := testCluster(t, s, true, publishedObjects(s.caPEM)...)
	e, err := c.discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	e.MaxCheckpointBytes /= 2
	client, _, err := c.connect(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	e.Name = "another"
	if _, _, err = c.connect(t.Context(), e); err == nil || !strings.Contains(err.Error(), "not the executor this session used") {
		t.Fatalf("another executor: %v", err)
	}
}
